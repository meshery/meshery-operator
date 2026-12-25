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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	brokerpackage "github.com/meshery/meshery-operator/pkg/broker"
	"github.com/meshery/meshery-operator/pkg/metrics"
	"github.com/meshery/meshery-operator/pkg/utils"
	meshkiterrors "github.com/meshery/meshkit/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kubeerror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// BrokerReconciler reconciles a Broker object
type BrokerReconciler struct {
	client.Client
	KubeConfig   *rest.Config
	Clientset    *kubernetes.Clientset
	Scheme       *runtime.Scheme
	Recorder     record.EventRecorder
	ConnzQuerier brokerpackage.ConnzQuerier
	Log          logr.Logger
}

const (
	brokerFinalizer = "broker.meshery.io/finalizer"
	// brokerControllerName labels this controller's reconciliation metrics.
	brokerControllerName = "broker"
	// brokerFieldManager is the stable Server-Side Apply field manager for all
	// broker-owned objects. It must not change across releases, or the API
	// server would treat previously-applied fields as orphaned.
	brokerFieldManager = "meshery-operator-broker"
	// connzPollInterval controls how often BrokerReconciler refreshes
	// Broker.Status.Connections from the NATS /connz monitoring endpoints.
	connzPollInterval = 30 * time.Second
	// brokerExternalAuthSecretsAnnotation records credential Secrets that
	// another controller manages, as a comma-separated list of Secret names.
	// The Broker remembers them so a Secret that is temporarily missing or
	// has no token is left for its owner to restore instead of being replaced
	// by an operator-generated token. Removing a name from this annotation
	// (or deleting the annotation) returns that Secret to Broker management.
	brokerExternalAuthSecretsAnnotation = "broker.meshery.io/external-auth-secrets"
	externalAuthSecretRetryInterval     = 5 * time.Second
)

// errExternalAuthSecretPending signals that an externally managed credential
// Secret is missing or has no token yet. Reconciliation waits for its owner to
// restore it instead of writing a token of its own.
var errExternalAuthSecretPending = errors.New("waiting for externally managed credential Secret")

// +kubebuilder:rbac:groups=meshery.io,resources=brokers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=meshery.io,resources=brokers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=meshery.io,resources=brokers/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps;secrets,verbs=get;list;watch;create;update;patch;delete

// Reconcile is the main reconciliation loop
func (r *BrokerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	start := time.Now()
	defer func() {
		metrics.ReconcileTotal.WithLabelValues(brokerControllerName).Inc()
		metrics.ReconcileDuration.WithLabelValues(brokerControllerName).Observe(time.Since(start).Seconds())
		if reconcileErr != nil {
			metrics.ReconcileErrors.WithLabelValues(brokerControllerName).Inc()
		}
	}()

	log := r.Log.WithValues("controller", "Broker", "namespace", req.NamespacedName)
	log.Info("Reconciling broker")

	baseResource := &mesheryv1alpha1.Broker{}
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
	if controllerutil.ContainsFinalizer(baseResource, brokerFinalizer) {
		if res, err := r.removeFinalizer(ctx, log, baseResource); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
	}

	// main reconciliation
	return r.performReconciliation(ctx, log, baseResource)
}

// handleGetError handles errors from fetching the broker resource
func (r *BrokerReconciler) handleGetError(log logr.Logger, err error) (ctrl.Result, error) {
	if kubeerror.IsNotFound(err) {
		log.Info("Broker resource not found, likely already deleted")
		return ctrl.Result{}, nil
	}
	log.Error(err, "Failed to get broker resource")
	return ctrl.Result{}, ErrGetBroker(err)
}

// handleDeletion handles the deletion of a broker resource with finalizers
func (r *BrokerReconciler) handleDeletion(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.Broker) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(baseResource, brokerFinalizer) {
		log.Info("Broker is being deleted (no finalizers)")
		return ctrl.Result{}, nil
	}

	log.Info("Executing broker finalizers")
	if err := r.Cleanup(ctx, baseResource); err != nil {
		log.Error(err, "Failed to cleanup broker")
		_ = r.updateStatusCondition(ctx, baseResource, "Cleanup", v1.ConditionFalse, "CleanupFailed", err.Error())
		return ctrl.Result{}, ErrDeleteBroker(err)
	}

	return r.removeFinalizer(ctx, log, baseResource)
}

// removeFinalizer removes the finalizer from the broker resource
func (r *BrokerReconciler) removeFinalizer(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.Broker) (ctrl.Result, error) {
	if removed := controllerutil.RemoveFinalizer(baseResource, brokerFinalizer); !removed {
		log.Info("Finalizer not found, likely already removed")
		return ctrl.Result{}, nil
	}
	if err := r.Update(ctx, baseResource); err != nil {
		if kubeerror.IsConflict(err) {
			log.Error(err, "Conflict while removing finalizer, requeuing to retry")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		log.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}
	log.Info("Broker legacy finalizer removed")
	return ctrl.Result{RequeueAfter: 0}, nil
}

// performReconciliation performs the main broker reconciliation logic
func (r *BrokerReconciler) performReconciliation(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.Broker) (ctrl.Result, error) {
	rolloutComplete, err := r.reconcileBroker(ctx, baseResource)
	if err != nil {
		if errors.Is(err, errExternalAuthSecretPending) {
			log.Info("Waiting for an externally managed credential Secret", "error", err.Error())
			if condErr := r.updateStatusCondition(ctx, baseResource, "Ready", v1.ConditionFalse, "WaitingForAuthSecret", err.Error()); condErr != nil {
				log.Error(condErr, "Failed to update broker Ready condition")
			}
			return ctrl.Result{RequeueAfter: externalAuthSecretRetryInterval}, nil
		}
		log.Error(err, "Broker reconciliation failed")
		_ = r.updateStatusCondition(ctx, baseResource, "Ready", v1.ConditionFalse, "ReconciliationFailed", err.Error())
		return ctrl.Result{}, err
	}

	// Check broker health; still refresh connection summary so partial outages
	// do not leave stale reachableReplicas / partial:false in Broker status.
	if retryAfter, healthErr := r.checkBrokerHealthStatus(ctx, baseResource); healthErr != nil {
		r.reconcileBrokerConnections(ctx, log, baseResource)
		return healthCheckResult(log, retryAfter, healthErr)
	}

	// Get broker endpoint
	if err = r.getBrokerEndpoint(ctx, log, baseResource); err != nil {
		return ctrl.Result{}, err
	}

	status, reason, message := v1.ConditionTrue, "ReconciliationSuccessful", "Broker reconciled successfully"
	if !rolloutComplete {
		status, reason, message = v1.ConditionFalse, "RolloutInProgress", "Waiting for the NATS StatefulSet rollout to complete"
	}
	if err = r.updateStatusCondition(ctx, baseResource, "Ready", status, reason, message); err != nil {
		log.Error(err, "Failed to update broker Ready condition")
	}

	// Publish first: MeshSync must see the new endpoint before cleanup waits
	// for consumer rollouts. Do not prune on a failed/conflicting status patch.
	if result, patchErr := r.patchBrokerStatus(ctx, log, baseResource); patchErr != nil || result.RequeueAfter > 0 {
		return result, patchErr
	}
	if !rolloutComplete {
		r.reconcileBrokerConnections(ctx, log, baseResource)
		// Keep refreshing status.connections on the poll interval even if the
		// rollout stalls without generating owned-object events.
		return ctrl.Result{RequeueAfter: connzPollInterval}, nil
	}
	cleanupResult, err := r.reconcileBrokerCleanup(ctx, baseResource)
	r.reconcileBrokerConnections(ctx, log, baseResource)
	if err != nil || cleanupResult.RequeueAfter > 0 {
		return cleanupResult, err
	}
	return ctrl.Result{RequeueAfter: connzPollInterval}, nil
}

// reconcileBrokerCleanup schedules migration retries and reports cleanup failures in Broker status.
func (r *BrokerReconciler) reconcileBrokerCleanup(ctx context.Context, baseResource *mesheryv1alpha1.Broker) (ctrl.Result, error) {
	retryAfter, err := r.cleanupObsoleteBrokerResources(ctx, baseResource)
	if err != nil {
		err = ErrCleanupBroker(baseResource.Namespace, baseResource.Name, err)
		_ = r.updateStatusCondition(ctx, baseResource, "Cleanup", v1.ConditionFalse, "CleanupFailed", err.Error())
		return ctrl.Result{}, err
	}
	if retryAfter > 0 {
		return ctrl.Result{RequeueAfter: retryAfter}, nil
	}
	if condition := meta.FindStatusCondition(baseResource.Status.Conditions, "Cleanup"); condition != nil && condition.Status != v1.ConditionTrue {
		if err := r.updateStatusCondition(ctx, baseResource, "Cleanup", v1.ConditionTrue, "CleanupSucceeded", "No obsolete legacy broker workloads or services remain"); err != nil {
			return ctrl.Result{}, ErrUpdateResource(err)
		}
	}
	return ctrl.Result{}, nil
}

const (
	healthCheckRetryInterval = 5 * time.Second
	healthCheckFailedReason  = "HealthCheckFailed"
)

// checkWorkloadHealth evaluates a workload health check, records Ready=False on
// failure, and requests a timed requeue when the workload is still starting up
// rather than failing an API lookup.
func checkWorkloadHealth(
	check func() error,
	recordCondition func(message string),
	notReadyCode string,
	wrapConditionMessage bool,
) (time.Duration, error) {
	rawErr := check()
	if rawErr == nil {
		return 0, nil
	}
	wrapped := ErrCheckHealth(rawErr)
	if wrapConditionMessage {
		recordCondition(wrapped.Error())
	} else {
		recordCondition(rawErr.Error())
	}
	if meshkiterrors.GetCode(rawErr) == notReadyCode {
		return healthCheckRetryInterval, wrapped
	}
	return 0, wrapped
}

// healthCheckResult turns a workload health failure into a controller-runtime
// return pair without ever returning both a non-zero Result and a non-nil err.
func healthCheckResult(log logr.Logger, retryAfter time.Duration, err error) (ctrl.Result, error) {
	if retryAfter > 0 {
		log.Info("Health check failed, will retry in 5 seconds", "error", err)
		return ctrl.Result{RequeueAfter: retryAfter}, nil
	}
	log.Error(err, "Health check failed")
	return ctrl.Result{}, err
}

func (r *BrokerReconciler) checkBrokerHealthStatus(ctx context.Context, baseResource *mesheryv1alpha1.Broker) (time.Duration, error) {
	return checkWorkloadHealth(
		func() error { return brokerpackage.CheckHealth(ctx, baseResource, r.Client) },
		func(message string) {
			_ = r.updateStatusCondition(ctx, baseResource, "Ready", v1.ConditionFalse, healthCheckFailedReason, message)
		},
		brokerpackage.ErrBrokerReplicasNotReadyCode,
		false,
	)
}

// apiServerHost returns the Kubernetes API server host when a rest.Config is
// provided, or an empty string otherwise.
func apiServerHost(cfg *rest.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Host
}

// getBrokerEndpoint retrieves the broker endpoint
func (r *BrokerReconciler) getBrokerEndpoint(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.Broker) error {
	if err := brokerpackage.GetEndpoint(ctx, baseResource, r.Client, apiServerHost(r.KubeConfig)); err != nil {
		err = ErrGetEndpoint(err)
		log.Error(err, "Unable to get the broker endpoint")
		_ = r.updateStatusCondition(ctx, baseResource, "Ready", v1.ConditionFalse, "EndpointFailed", err.Error())
		return err
	}
	return nil
}

// patchBrokerStatus patches the broker resource status
func (r *BrokerReconciler) patchBrokerStatus(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.Broker) (ctrl.Result, error) {
	patch, err := utils.Marshal(baseResource)
	if err != nil {
		err = ErrMarshal(err)
		log.Error(err, "Unable to marshal broker resource")
		return ctrl.Result{}, err
	}

	err = r.Status().Patch(ctx, baseResource, client.RawPatch(types.MergePatchType, []byte(patch)))
	if err != nil {
		if kubeerror.IsConflict(err) {
			log.Error(err, "Conflict while patching broker resource, requeuing to retry")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		err = ErrUpdateResource(err)
		log.Error(err, "Unable to patch broker resource")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// reconcileBrokerConnections polls the NATS monitoring /connz endpoints and
// updates Broker.Status.Connections only when the summary changes. Polling and
// status-patch errors are non-fatal so transient /connz issues never block
// reconciliation or flap the Ready condition.
func (r *BrokerReconciler) reconcileBrokerConnections(ctx context.Context, log logr.Logger, baseResource *mesheryv1alpha1.Broker) {
	summary := brokerpackage.CollectConnections(ctx, baseResource.Namespace, baseResource.Spec.Size, r.ConnzQuerier)
	if brokerpackage.ConnectionSummariesEqual(baseResource.Status.Connections, summary) {
		return
	}

	// Include "partial" explicitly so a recovered poll (partial: true -> false)
	// clears the stored true value under JSON Merge Patch even when Partial
	// carries omitempty on the Go struct.
	patchPayload, err := json.Marshal(map[string]any{
		"status": map[string]any{
			"connections": map[string]any{
				"totalClients":      summary.TotalClients,
				"reachableReplicas": summary.ReachableReplicas,
				"desiredReplicas":   summary.DesiredReplicas,
				"partial":           summary.Partial,
			},
		},
	})
	if err != nil {
		log.V(1).Error(err, "Unable to marshal broker connection summary patch")
		return
	}

	if err := r.Status().Patch(ctx, baseResource, client.RawPatch(types.MergePatchType, patchPayload)); err != nil {
		log.V(1).Error(err, "Unable to patch broker connection summary")
		return
	}
	baseResource.Status.Connections = summary
}

// updateStatusCondition updates the status condition and handles conflicts gracefully
func (r *BrokerReconciler) updateStatusCondition(ctx context.Context, broker *mesheryv1alpha1.Broker, conditionType string, status v1.ConditionStatus, reason, message string) error {
	log := r.Log.WithValues("broker", broker.Name, "namespace", broker.Namespace)

	meta.RemoveStatusCondition(&broker.Status.Conditions, legacyProcessingCondition)
	meta.SetStatusCondition(&broker.Status.Conditions, v1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: broker.GetGeneration(),
	})

	if err := r.Status().Update(ctx, broker); err != nil {
		if kubeerror.IsConflict(err) {
			log.V(1).Error(err, "Conflict while updating status, will retry on next reconcile")
			return nil
		}
		return err
	}
	return nil
}

func (r *BrokerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Own the Service and ConfigMaps in addition to the StatefulSet so that a
	// Service type/port edit or a late LoadBalancer IP assignment re-enqueues the
	// Broker and the endpoint is recomputed (WS-3 §4.3 #15, WS-4 §6.2.1).
	return ctrl.NewControllerManagedBy(mgr).
		For(&mesheryv1alpha1.Broker{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Complete(r)
}

func (r *BrokerReconciler) Cleanup(ctx context.Context, baseResource *mesheryv1alpha1.Broker) error {
	log := r.Log.WithValues("broker", baseResource.Name, "namespace", baseResource.Namespace)
	log.Info("Cleaning up broker resources")
	objects := brokerpackage.GetObjects(baseResource)
	for _, object := range objects {
		log.Info("Deleting broker object", "kind", object.GetObjectKind().GroupVersionKind().Kind, "name", object.GetName())
		err := r.Delete(ctx, object)
		if err != nil {
			// check if this request is due to object not found
			if kubeerror.IsNotFound(err) {
				log.V(1).Info("Object not found, skipping", "name", object.GetName())
				continue
			}
			log.Error(err, "Unable to delete broker object", "name", object.GetName())
			return ErrDeleteBroker(err)
		}
	}
	log.Info("Successfully cleaned up broker resources")
	return nil
}

// reconcileBroker drives every broker-owned object to its desired state with a
// single Server-Side Apply per object. SSA reconciles only the operator-owned
// fields and leaves server-defaulted fields (clusterIP, nodePort,
// healthCheckNodePort, StatefulSet/Pod defaults) untouched, which eliminates the
// read-modify-DeepEqual hot-loop the old sync helpers caused (WS-3 §4.3 #13,
// §6.2.2). Applying the full ordered object set every reconcile also removes the
// "return after first Create" partial-progress behaviour (#16). The return
// value reports whether the NATS StatefulSet has finished rolling out.
func (r *BrokerReconciler) reconcileBroker(ctx context.Context, baseResource *mesheryv1alpha1.Broker) (bool, error) {
	// The NATS StatefulSet reads its token from the meshery-nats-auth Secret, so
	// that Secret must exist before the pod starts. Generate it once and keep the
	// existing token on subsequent reconciles (SSA-applying a fresh random token
	// every reconcile would rotate it and drop client connections).
	if err := r.ensureAuthSecret(ctx, baseResource); err != nil {
		return false, err
	}
	rolloutComplete := false
	for _, object := range brokerpackage.GetObjects(baseResource) {
		object.SetNamespace(baseResource.Namespace)
		if err := ctrl.SetControllerReference(baseResource, object, r.Scheme); err != nil {
			return false, ErrReconcileBroker(err)
		}
		if err := r.apply(ctx, object); err != nil {
			return false, ErrReconcileBroker(err)
		}
		if workload, ok := object.(*appsv1.StatefulSet); ok && workload.Spec.Replicas != nil {
			// Apply returns the accepted spec and status. The informer cache
			// may still report a complete rollout for the previous spec.
			rolloutComplete = brokerpackage.StatefulSetRolloutComplete(workload, *workload.Spec.Replicas)
		}
	}
	return rolloutComplete, nil
}

// ensureAuthSecret prepares the client token and, for clustered brokers, a
// separate route password before applying the StatefulSet. The route Secret is
// retained across scale-downs so scaling back up reuses it.
func (r *BrokerReconciler) ensureAuthSecret(ctx context.Context, baseResource *mesheryv1alpha1.Broker) error {
	if err := r.ensureBrokerSecret(ctx, baseResource, brokerpackage.AuthSecretName); err != nil {
		return err
	}
	if baseResource.Spec.Size > 1 {
		return r.ensureBrokerSecret(ctx, baseResource, brokerpackage.RouteAuthSecretName)
	}
	return nil
}

// ensureBrokerSecret generates a credential once and repairs missing or empty
// keys, and ensures pre-existing unowned Secrets are controlled by the Broker so
// the Owns(&corev1.Secret{}) watch can self-heal them. The NATS container
// references the key through a non-optional selector.
//
// Secrets controlled by another controller, such as one created by
// ExternalSecrets, are never written. Once seen, their names are recorded on the
// Broker so that a temporary disappearance or an empty token is left for the
// owner to restore rather than replaced with a generated token.
func (r *BrokerReconciler) ensureBrokerSecret(ctx context.Context, baseResource *mesheryv1alpha1.Broker, name string) error {
	key := types.NamespacedName{Name: name, Namespace: baseResource.Namespace}
	existing := &corev1.Secret{}
	err := r.Get(ctx, key, existing)
	if err == nil {
		return r.reconcileExistingBrokerSecret(ctx, baseResource, existing)
	}
	if !kubeerror.IsNotFound(err) {
		return ErrGetBroker(err)
	}
	if isAuthSecretExternallyManaged(baseResource, name) {
		return externalAuthSecretPendingError(name)
	}

	token, err := brokerpackage.GenerateToken()
	if err != nil {
		return ErrCreateBroker(err)
	}
	secret := brokerpackage.BuildAuthSecret(baseResource.Namespace, token)
	secret.Name = name
	if err := ctrl.SetControllerReference(baseResource, secret, r.Scheme); err != nil {
		return ErrReconcileBroker(err)
	}
	if err := r.Create(ctx, secret); err != nil {
		if kubeerror.IsAlreadyExists(err) {
			// Created at the same moment elsewhere: inspect the existing Secret
			// so an externally managed one is recorded and left untouched.
			if getErr := r.Get(ctx, key, existing); getErr != nil {
				return ErrGetBroker(getErr)
			}
			return r.reconcileExistingBrokerSecret(ctx, baseResource, existing)
		}
		return ErrCreateBroker(err)
	}
	return nil
}

// reconcileExistingBrokerSecret repairs an empty or missing token key and
// attaches the Broker as controller owner when the Secret has no existing
// controller OwnerReference. A Secret that is controlled by another controller,
// or that was previously recorded as externally managed, is left untouched.
func (r *BrokerReconciler) reconcileExistingBrokerSecret(ctx context.Context, baseResource *mesheryv1alpha1.Broker, existing *corev1.Secret) error {
	if !v1.IsControlledBy(existing, baseResource) &&
		(v1.GetControllerOf(existing) != nil || isAuthSecretExternallyManaged(baseResource, existing.Name)) {
		if err := r.recordExternalAuthSecret(ctx, baseResource, existing.Name); err != nil {
			return err
		}
		if len(existing.Data["token"]) == 0 {
			return externalAuthSecretPendingError(existing.Name)
		}
		return nil
	}

	needsUpdate := false
	if len(existing.Data["token"]) == 0 {
		token, err := brokerpackage.GenerateToken()
		if err != nil {
			return ErrCreateBroker(err)
		}
		if existing.Data == nil {
			existing.Data = map[string][]byte{}
		}
		existing.Data["token"] = []byte(token)
		needsUpdate = true
	}
	if v1.GetControllerOf(existing) == nil {
		if err := ctrl.SetControllerReference(baseResource, existing, r.Scheme); err != nil {
			return ErrReconcileBroker(err)
		}
		needsUpdate = true
	}
	if needsUpdate {
		if err := r.Update(ctx, existing); err != nil {
			return ErrUpdateResource(err)
		}
	}
	return nil
}

// externalAuthSecretPendingError reports that a credential Secret another
// controller manages is missing a token. It wraps errExternalAuthSecretPending
// so performReconciliation requeues without treating the wait as a failure.
func externalAuthSecretPendingError(name string) error {
	return fmt.Errorf("%w %q", errExternalAuthSecretPending, name)
}

// externalAuthSecretNames returns the sorted credential Secret names recorded
// as managed by another controller.
func externalAuthSecretNames(baseResource *mesheryv1alpha1.Broker) []string {
	raw := baseResource.Annotations[brokerExternalAuthSecretsAnnotation]
	if raw == "" {
		return nil
	}
	seen := map[string]struct{}{}
	names := make([]string, 0, 2)
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// isAuthSecretExternallyManaged reports whether the Broker has already seen
// this credential Secret controlled by another controller.
func isAuthSecretExternallyManaged(baseResource *mesheryv1alpha1.Broker, name string) bool {
	for _, recorded := range externalAuthSecretNames(baseResource) {
		if recorded == name {
			return true
		}
	}
	return false
}

// recordExternalAuthSecret records on the Broker that a credential Secret is
// managed by another controller. The annotation is written before returning so
// a later reconcile still remembers the ownership when the Secret is missing.
//
// The Broker is re-read before each write and the update is retried on conflict
// so a concurrent Broker edit cannot discard the recorded ownership or another
// controller's annotation entries. Removing this annotation entry (or the whole
// annotation) returns the Secret to Broker management.
func (r *BrokerReconciler) recordExternalAuthSecret(ctx context.Context, baseResource *mesheryv1alpha1.Broker, name string) error {
	if isAuthSecretExternallyManaged(baseResource, name) {
		return nil
	}
	key := client.ObjectKeyFromObject(baseResource)
	var getErr error
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		getErr = nil
		if err := r.Get(ctx, key, baseResource); err != nil {
			getErr = err
			return err
		}
		if isAuthSecretExternallyManaged(baseResource, name) {
			return nil
		}
		names := append(externalAuthSecretNames(baseResource), name)
		sort.Strings(names)
		if baseResource.Annotations == nil {
			baseResource.Annotations = map[string]string{}
		}
		baseResource.Annotations[brokerExternalAuthSecretsAnnotation] = strings.Join(names, ",")
		return r.Update(ctx, baseResource)
	})
	if err != nil {
		if getErr != nil {
			return ErrGetBroker(getErr)
		}
		return ErrUpdateResource(err)
	}
	return nil
}

// apply performs a Server-Side Apply of a single owned object using a stable
// field manager.
func (r *BrokerReconciler) apply(ctx context.Context, obj client.Object) error {
	return serverSideApply(ctx, r.Client, r.Scheme, obj, brokerFieldManager)
}
