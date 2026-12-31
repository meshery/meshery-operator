/*
Copyright Meshery Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/go-logr/logr"
	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	brokerpackage "github.com/meshery/meshery-operator/pkg/broker"
	meshsyncpackage "github.com/meshery/meshery-operator/pkg/meshsync"
	"github.com/meshery/meshery-operator/pkg/metrics"
	"github.com/meshery/meshery-operator/pkg/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kubeerror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	util "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// MeshSyncReconciler reconciles a MeshSync object
type MeshSyncReconciler struct {
	client.Client
	KubeConfig *rest.Config
	Clientset  *kubernetes.Clientset
	Scheme     *runtime.Scheme
	Log        logr.Logger
	// ServiceAccountName is the ServiceAccount MeshSync pods run under, resolved
	// once at startup from MESHSYNC_SERVICE_ACCOUNT
	// (meshsyncpackage.ResolveServiceAccountName). Empty keeps the builder's
	// legacy default, the operator's own ServiceAccount.
	ServiceAccountName string
}

const (
	meshsyncFinalizer = "meshsync.meshery.io/finalizer"
	// meshsyncControllerName labels this controller's reconciliation metrics.
	meshsyncControllerName = "meshsync"
	// meshsyncFieldManager is the stable Server-Side Apply field manager for the
	// MeshSync Deployment.
	meshsyncFieldManager = "meshery-operator-meshsync"
	// meshsyncReadyCondition is the condition Meshery Server and users read for
	// MeshSync health. Failures set it False with a reason and the error, the
	// same contract the Broker controller follows.
	meshsyncReadyCondition = "Ready"
	// legacyFailedCondition was written by earlier releases with status False
	// and a failure message, which read as "not failed" while describing a
	// failure. Failures are now reported on Ready; any leftover Failed
	// condition is dropped on the next status write.
	legacyFailedCondition = "Failed"
	// legacyProcessingCondition was set to True on every reconcile by earlier
	// releases and never cleared, so a Ready resource still read as being
	// reconciled. Any leftover is dropped on the next status write.
	legacyProcessingCondition = "Processing"
)

// natsTokenSecretKey is the key in the meshery-nats-auth Secret holding the NATS token.
const natsTokenSecretKey = "token"

// +kubebuilder:rbac:groups=meshery.io,resources=meshsyncs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=meshery.io,resources=meshsyncs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=meshery.io,resources=meshsyncs/finalizers,verbs=update
// +kubebuilder:rbac:groups=meshery.io,resources=brokers,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete

// Reconcile reconciles the MeshSync resource
func (r *MeshSyncReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	start := time.Now()
	defer func() {
		metrics.ReconcileTotal.WithLabelValues(meshsyncControllerName).Inc()
		metrics.ReconcileDuration.WithLabelValues(meshsyncControllerName).Observe(time.Since(start).Seconds())
		if reconcileErr != nil {
			metrics.ReconcileErrors.WithLabelValues(meshsyncControllerName).Inc()
		}
	}()

	log := r.Log
	log = log.WithValues("controller", "MeshSync")
	log = log.WithValues("namespace", req.NamespacedName)
	log.Info("Reconciling MeshSync")
	baseResource := &mesheryv1alpha1.MeshSync{}

	// Check if resource exists
	err := r.Get(ctx, req.NamespacedName, baseResource)
	if err != nil {
		return r.handleGetError(log, err)
	}
	// resource deletion
	if baseResource.GetDeletionTimestamp() != nil {
		return r.handleDeletion(ctx, log, baseResource)
	}

	// Kubernetes garbage-collects our dependents through their owner references.
	// Retire the legacy finalizer on live objects before namespace teardown can
	// remove the operator. Preserve finalizers installed by other controllers.
	if util.ContainsFinalizer(baseResource, meshsyncFinalizer) {
		if res, err := r.removeFinalizer(ctx, log, baseResource); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
	}
	return r.performReconciliation(ctx, log, baseResource)

}

func (r *MeshSyncReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Watch Broker objects so a change to a referenced Broker's endpoint
	// re-enqueues the MeshSync that consumes it, propagating the new BROKER_URL
	// without manual intervention (WS-3 §4.3 #15, WS-4 §6.2.4).
	// Watch the client Service for namespace-only references, which can work
	// without a Broker object to trigger reconciliation.
	// Own the mirrored auth Secret in addition to the Deployment so that deletion
	// or out-of-band mutation of meshery-nats-auth re-enqueues MeshSync and
	// self-heals the credential required by the pod's secretKeyRef.
	// Watch the source auth Secret in the Broker namespace so that out-of-band
	// token rotation propagates the latest token into mirrored Secrets.
	return ctrl.NewControllerManagedBy(mgr).
		For(&mesheryv1alpha1.MeshSync{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Secret{}).
		Watches(&mesheryv1alpha1.Broker{}, handler.EnqueueRequestsFromMapFunc(r.meshsyncsForBroker)).
		Watches(
			&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.meshsyncsForBrokerService),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetName() == brokerpackage.NATSServiceName
			})),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.meshsyncsForAuthSecret),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj != nil && obj.GetName() == brokerpackage.AuthSecretName
			})),
		).
		Complete(r)
}

// meshsyncsForBroker maps a Broker event to reconcile requests for every
// MeshSync that references it as a native broker. It accepts any client.Object
// so that Broker updates trigger re-reconciliation regardless of whether the
// informer delivers v1alpha1 or v1alpha2 storage-version instances. It also
// resolves omitted namespace references, defaulting them to the MeshSync's namespace.
func (r *MeshSyncReconciler) meshsyncsForBroker(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj == nil {
		return nil
	}
	brokerName := obj.GetName()
	brokerNamespace := obj.GetNamespace()
	if brokerName == "" {
		return nil
	}

	var meshsyncs mesheryv1alpha1.MeshSyncList
	if err := r.List(ctx, &meshsyncs); err != nil {
		r.Log.Error(err, "unable to list MeshSync resources for Broker watch", "broker", brokerName, "namespace", brokerNamespace)
		return nil
	}

	var requests []reconcile.Request
	for i := range meshsyncs.Items {
		native := meshsyncs.Items[i].Spec.Broker.Native
		if native == (mesheryv1alpha1.NativeMeshsyncBroker{}) {
			continue
		}
		if native.Name != "" && native.Name != brokerName {
			continue
		}
		targetNamespace := native.Namespace
		if targetNamespace == "" {
			targetNamespace = meshsyncs.Items[i].Namespace
		}
		if targetNamespace == brokerNamespace {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Name:      meshsyncs.Items[i].Name,
				Namespace: meshsyncs.Items[i].Namespace,
			}})
		}
	}
	return requests
}

// meshsyncsForBrokerService enqueues MeshSyncs that resolve their broker
// directly from the NATS client Service, including cross-namespace references.
func (r *MeshSyncReconciler) meshsyncsForBrokerService(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj == nil || obj.GetName() != brokerpackage.NATSServiceName {
		return nil
	}
	serviceNamespace := obj.GetNamespace()

	var meshsyncs mesheryv1alpha1.MeshSyncList
	if err := r.List(ctx, &meshsyncs); err != nil {
		r.Log.Error(err, "unable to list MeshSync resources for Broker Service watch", "namespace", serviceNamespace)
		return nil
	}

	var requests []reconcile.Request
	for i := range meshsyncs.Items {
		meshsync := &meshsyncs.Items[i]
		broker := meshsync.Spec.Broker
		if broker.Custom.URL == "" && broker.Native.Name == "" && broker.Native.Namespace == serviceNamespace {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(meshsync)})
		}
	}
	return requests
}

// meshsyncsForAuthSecret maps changes to the source NATS auth Secret in a
// Broker's namespace to reconcile requests for every MeshSync that references
// that Broker namespace. This ensures that out-of-band token rotation in the
// source Secret updates the mirrored Secret via Server-Side Apply.
func (r *MeshSyncReconciler) meshsyncsForAuthSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj == nil || obj.GetName() != brokerpackage.AuthSecretName {
		return nil
	}
	secretNamespace := obj.GetNamespace()
	if secretNamespace == "" {
		return nil
	}

	var meshsyncs mesheryv1alpha1.MeshSyncList
	if err := r.List(ctx, &meshsyncs); err != nil {
		r.Log.Error(err, "unable to list MeshSync resources for auth Secret watch", "secret", obj.GetName(), "namespace", secretNamespace)
		return nil
	}

	var requests []reconcile.Request
	for i := range meshsyncs.Items {
		native := meshsyncs.Items[i].Spec.Broker.Native
		if native == (mesheryv1alpha1.NativeMeshsyncBroker{}) {
			continue
		}
		targetNamespace := native.Namespace
		if targetNamespace == "" {
			targetNamespace = meshsyncs.Items[i].Namespace
		}
		if targetNamespace == secretNamespace {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Name:      meshsyncs.Items[i].Name,
				Namespace: meshsyncs.Items[i].Namespace,
			}})
		}
	}
	return requests
}

// performReconciliation performs the main meshsync reconciliation logic
func (r *MeshSyncReconciler) performReconciliation(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.MeshSync) (ctrl.Result, error) {
	// Get broker configuration
	if err := r.reconcileBrokerConfig(ctx, baseResource); err != nil {
		log.Error(err, "Failed to reconcile broker config")
		reconcileErr := ErrReconcileMeshsync(err)
		_ = r.updateStatusCondition(ctx, baseResource, meshsyncReadyCondition, v1.ConditionFalse, "BrokerConfigFailed", reconcileErr.Error())
		return ctrl.Result{}, reconcileErr
	}

	// Deploy meshsync resources
	if result, err := r.deployMeshsyncResources(ctx, log, baseResource); err != nil {
		return result, err
	}

	// Check meshsync health
	if retryAfter, healthErr := r.checkMeshsyncHealthStatus(ctx, baseResource); healthErr != nil {
		return healthCheckResult(log, retryAfter, healthErr)
	}

	// Update status to Ready
	if err := r.updateStatusCondition(ctx, baseResource, meshsyncReadyCondition, v1.ConditionTrue, "ReconciliationSuccessful", "meshsync reconciled successfully"); err != nil {
		log.Error(err, "Failed to update meshsync status to Ready")
	}

	// Patch the meshsync resource status
	return r.patchMeshsyncStatus(ctx, log, baseResource)
}

func (r *MeshSyncReconciler) deployMeshsyncResources(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.MeshSync) (ctrl.Result, error) {
	if err := r.reconcileMeshsync(ctx, baseResource); err != nil {
		log.Error(err, "Meshsync reconciliation failed")
		_ = r.updateStatusCondition(ctx, baseResource, meshsyncReadyCondition, v1.ConditionFalse, "ReconciliationFailed", err.Error())
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *MeshSyncReconciler) checkMeshsyncHealthStatus(ctx context.Context, baseResource *mesheryv1alpha1.MeshSync) (time.Duration, error) {
	return checkWorkloadHealth(
		func() error { return meshsyncpackage.CheckHealth(ctx, baseResource, r.Client) },
		func(message string) {
			_ = r.updateStatusCondition(ctx, baseResource, meshsyncReadyCondition, v1.ConditionFalse, healthCheckFailedReason, message)
		},
		meshsyncpackage.ErrMeshsyncReplicasNotReadyCode,
		true,
	)
}

func (r *MeshSyncReconciler) checkMeshsyncHealth(ctx context.Context, baseResource *mesheryv1alpha1.MeshSync) error {
	_, err := r.checkMeshsyncHealthStatus(ctx, baseResource)
	return err
}

func (r *MeshSyncReconciler) patchMeshsyncStatus(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.MeshSync) (ctrl.Result, error) {
	patch, err := utils.Marshal(baseResource)
	if err != nil {
		err = ErrMarshal(err)
		log.Error(err, "unable to marshal meshsync resource")
		return ctrl.Result{}, err
	}
	err = r.Status().Patch(ctx, baseResource, client.RawPatch(types.MergePatchType, []byte(patch)))
	if err != nil {
		if kubeerror.IsConflict(err) {
			log.Error(err, "conflict while patching meshsync resource, requeuing to retry")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		err = ErrUpdateResource(err)
		log.Error(err, "unable to patch meshsync resource")
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *MeshSyncReconciler) handleDeletion(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.MeshSync) (ctrl.Result, error) {
	if !util.ContainsFinalizer(baseResource, meshsyncFinalizer) {
		log.Info("meshsync resource is being deleted (no finalizers)")
		return ctrl.Result{}, nil
	}
	log.Info("Executing meshsync finalizers")
	if err := r.Cleanup(ctx, baseResource); err != nil {
		// update the status condition
		log.Error(err, "Failed to cleanup meshsync")
		_ = r.updateStatusCondition(ctx, baseResource, "Cleanup", v1.ConditionFalse, "CleanupFailed", err.Error())
		return ctrl.Result{}, ErrDeleteMeshsync(err)
	}

	return r.removeFinalizer(ctx, log, baseResource)
}

// removeFinalizer removes the finalizer from the meshsync resource
func (r *MeshSyncReconciler) removeFinalizer(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.MeshSync) (ctrl.Result, error) {
	util.RemoveFinalizer(baseResource, meshsyncFinalizer)
	if err := r.Update(ctx, baseResource); err != nil {
		if kubeerror.IsConflict(err) {
			log.Error(err, "Conflict while removing finalizer, requeuing to retry")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		log.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}
	log.Info("MeshSync legacy finalizer removed")
	return ctrl.Result{}, nil
}

func (r *MeshSyncReconciler) handleGetError(log logr.Logger, err error) (ctrl.Result, error) {
	if kubeerror.IsNotFound(err) {
		log.Info("meshsync resource not found, likely already deleted")
		return ctrl.Result{}, nil
	}
	log.Error(err, "unable to get meshsync resource")
	return ctrl.Result{}, ErrGetMeshsync(err)
}

func (r *MeshSyncReconciler) Cleanup(ctx context.Context, baseResource *mesheryv1alpha1.MeshSync) error {
	log := r.Log.WithValues("meshsync", baseResource.Name, "namespace", baseResource.Namespace)
	objects := meshsyncpackage.GetObjects(baseResource, "")
	log.Info("Cleaning up meshsync resources")
	for _, object := range objects {
		log.Info("Deleting meshsync object", "kind", object.GetObjectKind().GroupVersionKind().Kind, "name", object.GetName())
		err := r.Delete(ctx, object)
		if err != nil {
			if kubeerror.IsNotFound(err) {
				log.V(1).Info("Object not found, skipping", "name", object.GetName())
				// skip this is normal
				continue
			}
			log.Error(err, "Unable to delete meshsync object", "name", object.GetName())
			return ErrDeleteMeshsync(err)
		}
	}
	log.Info("Successfully cleaned up meshsync resources")
	return nil
}

// updateStatusCondition updates the status condition and handles conflicts gracefully
func (r *MeshSyncReconciler) updateStatusCondition(ctx context.Context, meshsync *mesheryv1alpha1.MeshSync, conditionType string, status v1.ConditionStatus, reason, message string) error {
	log := r.Log.WithValues("meshsync", meshsync.Name, "namespace", meshsync.Namespace)

	meta.RemoveStatusCondition(&meshsync.Status.Conditions, legacyFailedCondition)
	meta.RemoveStatusCondition(&meshsync.Status.Conditions, legacyProcessingCondition)
	meta.SetStatusCondition(&meshsync.Status.Conditions, v1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: meshsync.GetGeneration(),
	})
	if err := r.Status().Update(ctx, meshsync); err != nil {
		if kubeerror.IsConflict(err) {
			log.V(1).Error(err, "Conflict while updating status, will retry on next reconcile")
			return nil
		}
		return err
	}
	return nil
}

// reconcileBrokerConfig derives the NATS endpoint for the MeshSync workload
// from either a referenced native Broker or a custom broker URL. When a native
// Broker name is specified, the Broker custom resource is fetched and validated,
// preserving any external endpoint overrides. When only the namespace is specified,
// it preserves namespace-only references by deriving the endpoint directly from
// the namespace's client Service.
func (r *MeshSyncReconciler) reconcileBrokerConfig(ctx context.Context, baseResource *mesheryv1alpha1.MeshSync) error {
	if err := r.cleanupObsoleteMirroredSecret(ctx, baseResource); err != nil {
		return err
	}
	if baseResource.Spec.Broker.Custom.URL != "" {
		// Custom broker URLs may contain userinfo credentials; sanitize to keep
		// the status field credential-free.
		baseResource.Status.PublishingTo = sanitizePublishingURL(baseResource.Spec.Broker.Custom.URL)
		return nil
	}

	nullNativeResource := mesheryv1alpha1.NativeMeshsyncBroker{}
	if baseResource.Spec.Broker.Native != nullNativeResource {
		brokerNamespace := baseResource.Spec.Broker.Native.Namespace
		if brokerNamespace == "" {
			brokerNamespace = baseResource.Namespace
		}
		brokerName := baseResource.Spec.Broker.Native.Name

		brokerresource := &mesheryv1alpha1.Broker{}
		brokerresource.Namespace = brokerNamespace
		if brokerName != "" {
			brokerresource.Name = brokerName
			if err := r.Get(ctx, types.NamespacedName{Name: brokerName, Namespace: brokerNamespace}, brokerresource); err != nil {
				return ErrGetBroker(err)
			}
		}

		err := brokerpackage.GetEndpoint(ctx, brokerresource, r.Client, apiServerHost(r.KubeConfig))
		if err != nil {
			return ErrGetEndpoint(err)
		}
		// The status stays credential-free: the NATS token (if the broker uses
		// token auth) reaches the MeshSync pod via a secretKeyRef and $(VAR)
		// expansion, never through this broadly-readable field.
		baseResource.Status.PublishingTo = natsURL(brokerresource.Status.Endpoint.Internal)
	}

	return nil
}

// ensureBrokerTokenSecret makes the broker's NATS auth token consumable by the
// MeshSync pod through a secretKeyRef: a pod can only reference Secrets in its
// own namespace, so when the native broker lives elsewhere its auth Secret is
// mirrored (SSA) into the MeshSync's namespace. Returns the Secret name in the
// MeshSync's namespace and the brokerpackage.AuthHash of the token, or "" for
// both when the broker runs without token auth (or a custom broker URL is
// configured).
func (r *MeshSyncReconciler) ensureBrokerTokenSecret(ctx context.Context, m *mesheryv1alpha1.MeshSync) (string, string, error) {
	if m.Spec.Broker.Custom.URL != "" || m.Spec.Broker.Native == (mesheryv1alpha1.NativeMeshsyncBroker{}) {
		return "", "", r.deleteOrHandoffOwnedMirroredSecret(ctx, m)
	}
	brokerNamespace := m.Spec.Broker.Native.Namespace
	if brokerNamespace == "" {
		brokerNamespace = m.Namespace
	}
	if brokerNamespace == m.Namespace {
		if err := r.deleteOrHandoffOwnedMirroredSecret(ctx, m); err != nil {
			return "", "", err
		}
	}
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: brokerNamespace}, src); err != nil {
		if kubeerror.IsNotFound(err) {
			return "", "", r.deleteOrHandoffOwnedMirroredSecret(ctx, m)
		}
		return "", "", err
	}
	if len(src.Data[natsTokenSecretKey]) == 0 {
		return "", "", ErrAuthSecretMissingToken(brokerNamespace, brokerpackage.AuthSecretName)
	}
	authHash := brokerpackage.AuthHash(src.Data[natsTokenSecretKey])
	if brokerNamespace == m.Namespace {
		return brokerpackage.AuthSecretName, authHash, nil
	}

	if err := r.mirrorAuthSecret(ctx, m, src); err != nil {
		return "", "", err
	}
	return brokerpackage.AuthSecretName, authHash, nil
}

func (r *MeshSyncReconciler) mirrorAuthSecret(ctx context.Context, m *mesheryv1alpha1.MeshSync, src *corev1.Secret) error {
	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: m.Namespace}, existing)
	if err != nil && !kubeerror.IsNotFound(err) {
		return err
	}
	if err == nil {
		if ctrlRef := v1.GetControllerOf(existing); ctrlRef != nil && ctrlRef.UID != m.UID {
			return ErrAuthSecretMirrorConflict(m.Namespace, brokerpackage.AuthSecretName, ctrlRef.Kind, ctrlRef.Name)
		}
	}

	mirror := &corev1.Secret{
		TypeMeta:   v1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: v1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: m.Namespace, Labels: src.Labels},
		Type:       src.Type,
		Data:       src.Data,
	}
	if err := util.SetControllerReference(m, mirror, r.Scheme); err != nil {
		return err
	}
	return r.apply(ctx, mirror)
}

func (r *MeshSyncReconciler) cleanupObsoleteMirroredSecret(ctx context.Context, m *mesheryv1alpha1.MeshSync) error {
	if m == nil {
		return nil
	}
	if m.Spec.Broker.Custom.URL != "" || m.Spec.Broker.Native == (mesheryv1alpha1.NativeMeshsyncBroker{}) {
		return r.deleteOrHandoffOwnedMirroredSecret(ctx, m)
	}
	brokerNamespace := m.Spec.Broker.Native.Namespace
	if brokerNamespace == "" || brokerNamespace == m.Namespace {
		return r.deleteOrHandoffOwnedMirroredSecret(ctx, m)
	}
	src := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: brokerNamespace}, src)
	if kubeerror.IsNotFound(err) {
		return r.deleteOrHandoffOwnedMirroredSecret(ctx, m)
	}
	return err
}

func (r *MeshSyncReconciler) deleteOrHandoffOwnedMirroredSecret(ctx context.Context, m *mesheryv1alpha1.MeshSync) error {
	if m == nil || m.UID == "" {
		return nil
	}
	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: m.Namespace}, existing)
	if err != nil {
		if kubeerror.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !v1.IsControlledBy(existing, m) {
		return nil
	}
	if localBroker, ok, err := r.findLocalBroker(ctx, m); err != nil {
		return err
	} else if ok {
		return r.handoffSecretToBroker(ctx, m, existing, localBroker)
	}
	uid, rv := existing.UID, existing.ResourceVersion
	if err := r.Delete(ctx, existing, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !kubeerror.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *MeshSyncReconciler) findLocalBroker(ctx context.Context, m *mesheryv1alpha1.MeshSync) (*mesheryv1alpha1.Broker, bool, error) {
	var brokers mesheryv1alpha1.BrokerList
	if err := r.List(ctx, &brokers, client.InNamespace(m.Namespace)); err != nil {
		return nil, false, err
	}
	if len(brokers.Items) == 0 {
		return nil, false, nil
	}
	for i := range brokers.Items {
		if brokers.Items[i].DeletionTimestamp == nil && brokers.Items[i].Name == m.Spec.Broker.Native.Name {
			return &brokers.Items[i], true, nil
		}
	}
	for i := range brokers.Items {
		if brokers.Items[i].DeletionTimestamp == nil {
			return &brokers.Items[i], true, nil
		}
	}
	return nil, false, nil
}

func (r *MeshSyncReconciler) handoffSecretToBroker(ctx context.Context, m *mesheryv1alpha1.MeshSync, existing *corev1.Secret, broker *mesheryv1alpha1.Broker) error {
	filtered := make([]v1.OwnerReference, 0, len(existing.OwnerReferences))
	for _, ref := range existing.OwnerReferences {
		if ref.UID == m.UID {
			continue
		}
		filtered = append(filtered, ref)
	}
	existing.OwnerReferences = filtered
	if err := util.SetControllerReference(broker, existing, r.Scheme); err != nil {
		return err
	}
	if err := r.Update(ctx, existing); err != nil && !kubeerror.IsNotFound(err) {
		return err
	}
	return nil
}

// natsURL builds a scheme-qualified, credential-free broker URL.
func natsURL(hostPort string) string {
	if hostPort == "" {
		return ""
	}
	return "nats://" + hostPort
}

// sanitizePublishingURL strips userinfo credentials (username, password, token)
// from an endpoint URL so that status fields stay strictly credential-free.
// Fails closed by returning an empty string if the URL cannot be safely parsed.
func sanitizePublishingURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	normalized := rawURL
	if !strings.Contains(rawURL, "://") {
		normalized = "nats://" + rawURL
	}
	u, err := url.Parse(normalized)
	if err == nil && u.Host != "" {
		u.User = nil
		return u.String()
	}
	// Fail closed if parsing fails or no valid host was extracted
	return ""
}

// reconcileMeshsync drives the MeshSync Deployment to its desired state with a
// single Server-Side Apply, mirroring the Broker controller. SSA avoids the
// read-modify-DeepEqual hot-loop and lets the API server keep its defaulted
// fields (WS-3 §4.3 #13, §6.2.2).
func (r *MeshSyncReconciler) reconcileMeshsync(ctx context.Context, baseResource *mesheryv1alpha1.MeshSync) error {
	tokenSecret, authHash, err := r.ensureBrokerTokenSecret(ctx, baseResource)
	if err != nil {
		return ErrReconcileMeshsync(err)
	}
	desired := meshsyncpackage.GetServerObject(baseResource, tokenSecret, meshsyncpackage.WithServiceAccountName(r.ServiceAccountName))
	if deployment, ok := desired.(*appsv1.Deployment); ok {
		// MeshSync reads the token only when it starts: restart it when the token changes.
		brokerpackage.SetAuthHash(&deployment.Spec.Template, authHash)
	}
	desired.SetNamespace(baseResource.Namespace)
	if err := util.SetControllerReference(baseResource, desired, r.Scheme); err != nil {
		return ErrReconcileMeshsync(err)
	}
	if err := r.apply(ctx, desired); err != nil {
		return ErrReconcileMeshsync(err)
	}
	return nil
}

// apply performs a Server-Side Apply of the MeshSync Deployment using a stable
// field manager.
func (r *MeshSyncReconciler) apply(ctx context.Context, obj client.Object) error {
	return serverSideApply(ctx, r.Client, r.Scheme, obj, meshsyncFieldManager)
}
