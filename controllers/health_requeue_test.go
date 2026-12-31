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
	"testing"
	"time"

	"github.com/go-logr/logr"
	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	otherFinalizer          = "example.org/keep"
	testStatefulSetResource = "statefulsets"
	testDeploymentResource  = "deployments"
)

func healthTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := mesheryv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// ssaCreateOrIgnore simulates Server-Side Apply on controller-runtime's fake
// client so applied workloads exist with 0 ReadyReplicas for health checks.
func ssaCreateOrIgnore(ctx context.Context, cli client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if patch.Type() == types.ApplyPatchType {
		applied := obj.DeepCopyObject().(client.Object)
		applied.SetResourceVersion("")
		err := cli.Create(ctx, applied)
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	return cli.Patch(ctx, obj, patch, opts...)
}

func assertReconcileContract(t *testing.T, res ctrl.Result, err error, wantRequeue time.Duration, wantErr bool) {
	t.Helper()
	if !res.IsZero() && err != nil {
		t.Fatalf("returned both non-zero result (%+v) and non-nil error (%v)", res, err)
	}
	if (err != nil) != wantErr {
		t.Fatalf("err = %v, wantErr = %v", err, wantErr)
	}
	if res.RequeueAfter != wantRequeue {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, wantRequeue)
	}
}

func TestHealthCheckRequeueContract(t *testing.T) {
	scheme := healthTestScheme(t)

	t.Run("BrokerReconciler unready StatefulSet requeues after 5s without error", func(t *testing.T) {
		b := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, Finalizers: []string{brokerFinalizer, otherFinalizer}},
			Spec:       mesheryv1alpha1.BrokerSpec{Size: 1},
			Status: mesheryv1alpha1.BrokerStatus{Conditions: []metav1.Condition{
				{Type: legacyProcessingCondition, Status: metav1.ConditionTrue, Reason: "Reconciling"},
			}},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.Broker{}).WithObjects(b).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{Patch: ssaCreateOrIgnore})
		r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
		assertReconcileContract(t, res, err, healthCheckRetryInterval, false)

		current := &mesheryv1alpha1.Broker{}
		if getErr := c.Get(context.Background(), client.ObjectKeyFromObject(b), current); getErr != nil {
			t.Fatal(getErr)
		}
		if len(current.Finalizers) != 1 || current.Finalizers[0] != otherFinalizer {
			t.Fatalf("finalizers after reconcile = %v, want only %s", current.Finalizers, otherFinalizer)
		}
		ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != healthCheckFailedReason {
			t.Fatalf("Ready condition = %+v, want False/%s", ready, healthCheckFailedReason)
		}
		if stale := meta.FindStatusCondition(current.Status.Conditions, legacyProcessingCondition); stale != nil {
			t.Errorf("the legacy %s condition must be dropped, found %+v", legacyProcessingCondition, stale)
		}
	})

	t.Run("BrokerReconciler API lookup error returns err without RequeueAfter", func(t *testing.T) {
		b := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, Finalizers: []string{brokerFinalizer}},
			Spec:       mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.Broker{}).WithObjects(b).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: ssaCreateOrIgnore,
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.StatefulSet); ok {
					return apierrors.NewForbidden(schema.GroupResource{Group: appsv1.GroupName, Resource: testStatefulSetResource}, key.Name, nil)
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		})
		r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
		assertReconcileContract(t, res, err, 0, true)
	})

	t.Run("MeshSyncReconciler unready Deployment requeues after 5s without error", func(t *testing.T) {
		m := &mesheryv1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testMeshSyncName, Namespace: testMesheryNamespace, Finalizers: []string{meshsyncFinalizer, otherFinalizer}},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Custom: mesheryv1alpha1.CustomMeshsyncBroker{URL: testNatsURL},
				},
			},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.MeshSync{}).WithObjects(m).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{Patch: ssaCreateOrIgnore})
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		assertReconcileContract(t, res, err, healthCheckRetryInterval, false)

		current := &mesheryv1alpha1.MeshSync{}
		if getErr := c.Get(context.Background(), client.ObjectKeyFromObject(m), current); getErr != nil {
			t.Fatal(getErr)
		}
		if len(current.Finalizers) != 1 || current.Finalizers[0] != otherFinalizer {
			t.Fatalf("finalizers after reconcile = %v, want only %s", current.Finalizers, otherFinalizer)
		}
		ready := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != healthCheckFailedReason {
			t.Fatalf("Ready condition = %+v, want False/%s", ready, healthCheckFailedReason)
		}
	})

	t.Run("MeshSyncReconciler API lookup error returns err without RequeueAfter", func(t *testing.T) {
		m := &mesheryv1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testMeshSyncName, Namespace: testMesheryNamespace, Finalizers: []string{meshsyncFinalizer}},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Custom: mesheryv1alpha1.CustomMeshsyncBroker{URL: testNatsURL},
				},
			},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.MeshSync{}).WithObjects(m).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: ssaCreateOrIgnore,
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return apierrors.NewForbidden(schema.GroupResource{Group: appsv1.GroupName, Resource: testDeploymentResource}, key.Name, nil)
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		})
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		assertReconcileContract(t, res, err, 0, true)
	})
}

func TestDeletionRemovesLegacyFinalizer(t *testing.T) {
	scheme := healthTestScheme(t)
	ctx := context.Background()

	t.Run("BrokerReconciler strips legacy finalizer when DeletionTimestamp is set", func(t *testing.T) {
		b := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:       testBrokerName,
				Namespace:  testMesheryNamespace,
				Finalizers: []string{brokerFinalizer},
			},
			Spec: mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.Broker{}).WithObjects(b).Build()
		if err := c.Delete(ctx, b); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		// Verify fake client retained the object with DeletionTimestamp set due to finalizer.
		pending := &mesheryv1alpha1.Broker{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(b), pending); err != nil || pending.DeletionTimestamp.IsZero() {
			t.Fatalf("expected Broker pending deletion with finalizer, err=%v", err)
		}

		r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
		assertReconcileContract(t, res, err, 0, false)

		err = c.Get(ctx, client.ObjectKeyFromObject(b), &mesheryv1alpha1.Broker{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected Broker to be deleted after finalizer removal, got err=%v", err)
		}
	})

	t.Run("MeshSyncReconciler strips legacy finalizer when DeletionTimestamp is set", func(t *testing.T) {
		m := &mesheryv1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:       testMeshSyncName,
				Namespace:  testMesheryNamespace,
				Finalizers: []string{meshsyncFinalizer},
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Custom: mesheryv1alpha1.CustomMeshsyncBroker{URL: testNatsURL},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.MeshSync{}).WithObjects(m).Build()
		if err := c.Delete(ctx, m); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		pending := &mesheryv1alpha1.MeshSync{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(m), pending); err != nil || pending.DeletionTimestamp.IsZero() {
			t.Fatalf("expected MeshSync pending deletion with finalizer, err=%v", err)
		}

		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		assertReconcileContract(t, res, err, 0, false)

		err = c.Get(ctx, client.ObjectKeyFromObject(m), &mesheryv1alpha1.MeshSync{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected MeshSync to be deleted after finalizer removal, got err=%v", err)
		}
	})
}

// A resource that is Ready must not still say it is being reconciled.
func TestReadyMeshSyncIsNotProcessing(t *testing.T) {
	scheme := healthTestScheme(t)
	ctx := context.Background()
	m := &mesheryv1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testMeshSyncName, Namespace: testMesheryNamespace},
		Spec: mesheryv1alpha1.MeshSyncSpec{
			Size:   1,
			Broker: mesheryv1alpha1.MeshsyncBroker{Custom: mesheryv1alpha1.CustomMeshsyncBroker{URL: testNatsURL}},
		},
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&mesheryv1alpha1.MeshSync{}, &appsv1.Deployment{}).WithObjects(m).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{Patch: ssaCreateOrIgnore})
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}

	// The first reconcile creates the Deployment, the second one sees it ready.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := c.List(ctx, deployments, client.InNamespace(m.Namespace)); err != nil || len(deployments.Items) != 1 {
		t.Fatalf("deployments = %d, err = %v, want one", len(deployments.Items), err)
	}
	deployment := &deployments.Items[0]
	deployment.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}

	current := &mesheryv1alpha1.MeshSync{}
	if err := c.Get(ctx, req.NamespacedName, current); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(current.Status.Conditions, meshsyncReadyCondition) {
		t.Fatalf("conditions = %+v, want Ready=True", current.Status.Conditions)
	}
	if meta.IsStatusConditionTrue(current.Status.Conditions, legacyProcessingCondition) {
		t.Errorf("Processing is still True on a Ready MeshSync: %+v", current.Status.Conditions)
	}
}
