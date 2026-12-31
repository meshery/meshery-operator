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

	"github.com/go-logr/logr"
	"github.com/meshery/meshery-operator/api/v1alpha1"
	brokerpackage "github.com/meshery/meshery-operator/pkg/broker"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// NATS and MeshSync read the token from environment variables, which Kubernetes
// resolves only when a container starts. So a new token must change their pod
// templates; otherwise NATS keeps the old token and MeshSync, started with the
// new one, is refused.

// recordApplies builds a fake client that records the last applied object of
// type T and accepts every Server-Side Apply without storing it.
func recordApplies[T client.Object](t *testing.T, applied *T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := setupMeshSyncTestScheme(t)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
			config, ok := obj.(runtime.Unstructured)
			if !ok {
				t.Fatalf("unexpected apply configuration %T", obj)
			}
			sent := &unstructured.Unstructured{Object: config.UnstructuredContent()}
			typed, err := scheme.New(sent.GroupVersionKind())
			if err != nil {
				return err
			}
			object, ok := typed.(T)
			if !ok {
				return nil
			}
			*applied = object
			return runtime.DefaultUnstructuredConverter.FromUnstructured(sent.Object, object)
		},
	}).Build()
}

func setToken(t *testing.T, c client.Client, name, token string) {
	t.Helper()
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: name, Namespace: testMesheryNamespace}
	if err := c.Get(context.Background(), key, secret); err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	secret.Data = map[string][]byte{authTokenKey: []byte(token)}
	if err := c.Update(context.Background(), secret); err != nil {
		t.Fatalf("update %s: %v", key, err)
	}
}

func tokenSecret(name, token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testMesheryNamespace},
		Data:       map[string][]byte{authTokenKey: []byte(token)},
	}
}

func TestReconcileBrokerRestartsNATSWhenTheTokenChanges(t *testing.T) {
	ctx := context.Background()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID},
		Spec:       v1alpha1.BrokerSpec{Size: 1},
	}
	var applied *v1.StatefulSet
	c := recordApplies(t, &applied, broker, tokenSecret(brokerpackage.AuthSecretName, "t-one"))
	r := &BrokerReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard()}
	podHash := func() string {
		t.Helper()
		applied = nil
		if _, err := r.reconcileBroker(ctx, broker); err != nil {
			t.Fatalf("reconcileBroker: %v", err)
		}
		if applied == nil {
			t.Fatal("reconcileBroker applied no StatefulSet")
		}
		return applied.Spec.Template.Annotations[brokerpackage.AuthHashAnnotation]
	}

	first := podHash()
	if want := brokerpackage.AuthHash([]byte("t-one")); first != want {
		t.Fatalf("NATS pod template hash = %q, want %q", first, want)
	}
	if again := podHash(); again != first {
		t.Errorf("an unchanged token changed the NATS pod template: %q, then %q", first, again)
	}

	setToken(t, c, brokerpackage.AuthSecretName, "t-two")
	if second, want := podHash(), brokerpackage.AuthHash([]byte("t-two")); second != want {
		t.Errorf("after the token changed, NATS pod template hash = %q, want %q", second, want)
	}

	// A deleted Secret gets a new token, which NATS must get as well.
	if err := c.Delete(ctx, tokenSecret(brokerpackage.AuthSecretName, "")); err != nil {
		t.Fatal(err)
	}
	third := podHash()
	created := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}, created); err != nil {
		t.Fatal(err)
	}
	// The fake client keeps StringData as written; the API server would move it to Data.
	if want := brokerpackage.AuthHash([]byte(created.StringData[authTokenKey])); third != want {
		t.Errorf("after the Secret was recreated, NATS pod template hash = %q, want %q", third, want)
	}
}

// A clustered NATS also reads the password of its routes from the environment.
func TestReconcileBrokerRestartsClusteredNATSWhenTheRoutePasswordChanges(t *testing.T) {
	ctx := context.Background()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID},
		Spec:       v1alpha1.BrokerSpec{Size: 3},
	}
	var applied *v1.StatefulSet
	c := recordApplies(t, &applied, broker, tokenSecret(brokerpackage.AuthSecretName, "t-one"), tokenSecret(brokerpackage.RouteAuthSecretName, "r-one"))
	r := &BrokerReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard()}
	podHash := func() string {
		t.Helper()
		applied = nil
		if _, err := r.reconcileBroker(ctx, broker); err != nil {
			t.Fatalf("reconcileBroker: %v", err)
		}
		if applied == nil {
			t.Fatal("reconcileBroker applied no StatefulSet")
		}
		return applied.Spec.Template.Annotations[brokerpackage.AuthHashAnnotation]
	}

	if first, want := podHash(), brokerpackage.AuthHash([]byte("t-one"), []byte("r-one")); first != want {
		t.Fatalf("NATS pod template hash = %q, want %q", first, want)
	}
	setToken(t, c, brokerpackage.RouteAuthSecretName, "r-two")
	if second, want := podHash(), brokerpackage.AuthHash([]byte("t-one"), []byte("r-two")); second != want {
		t.Errorf("after only the route password changed, NATS pod template hash = %q, want %q", second, want)
	}
}

// A Secret created between the controller's Get and Create is repaired like any
// other existing Secret before its token is used.
func TestEnsureBrokerSecretRepairsASecretCreatedConcurrently(t *testing.T) {
	ctx := context.Background()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID},
	}
	key := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}
	hidden := true
	c := fake.NewClientBuilder().WithScheme(setupMeshSyncTestScheme(t)).
		WithObjects(broker, tokenSecret(brokerpackage.AuthSecretName, "")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && k == key && hidden {
					// The first Get runs before the other writer's Create.
					hidden = false
					return apierrors.NewNotFound(corev1.Resource("secrets"), k.Name)
				}
				return c.Get(ctx, k, obj, opts...)
			},
		}).Build()
	r := &BrokerReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard()}

	token, err := r.ensureBrokerSecret(ctx, broker, brokerpackage.AuthSecretName)
	if err != nil {
		t.Fatalf("ensureBrokerSecret: %v", err)
	}
	if hidden {
		t.Fatal("the test did not reach the concurrent-create path")
	}
	stored := &corev1.Secret{}
	if err := c.Get(ctx, key, stored); err != nil {
		t.Fatal(err)
	}
	if len(token) == 0 || string(token) != string(stored.Data[authTokenKey]) {
		t.Errorf("ensureBrokerSecret returned %q, want the repaired token %q", token, stored.Data[authTokenKey])
	}
	if owner := metav1.GetControllerOf(stored); owner == nil || owner.UID != testBrokerUID {
		t.Errorf("controller of the Secret = %+v, want the Broker", owner)
	}
}

func TestBrokersForAuthSecret(t *testing.T) {
	brokerHere := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace}}
	brokerElsewhere := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testOtherNamespace}}
	c := fake.NewClientBuilder().WithScheme(setupMeshSyncTestScheme(t)).WithObjects(brokerHere, brokerElsewhere).Build()
	r := &BrokerReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard()}
	want := types.NamespacedName{Name: testBrokerName, Namespace: testMesheryNamespace}

	for _, name := range []string{brokerpackage.AuthSecretName, brokerpackage.RouteAuthSecretName} {
		reqs := r.brokersForAuthSecret(context.Background(), tokenSecret(name, "t"))
		if len(reqs) != 1 || reqs[0].NamespacedName != want {
			t.Errorf("an event on %s enqueued %+v, want only %s", name, reqs, want)
		}
	}
	if reqs := r.brokersForAuthSecret(context.Background(), tokenSecret(testOtherSecretName, "t")); len(reqs) != 0 {
		t.Errorf("an event on another Secret enqueued %+v, want none", reqs)
	}
	if reqs := r.brokersForAuthSecret(context.Background(), nil); len(reqs) != 0 {
		t.Errorf("a nil object enqueued %+v, want none", reqs)
	}
}

func TestAuthSecretWatchSkipsDeletes(t *testing.T) {
	passes := func(check func(predicate.Predicate) bool) bool {
		for _, p := range authSecretPredicates() {
			if !check(p) {
				return false
			}
		}
		return true
	}

	for _, name := range []string{brokerpackage.AuthSecretName, brokerpackage.RouteAuthSecretName} {
		secret := tokenSecret(name, "t")
		if !passes(func(p predicate.Predicate) bool { return p.Create(event.CreateEvent{Object: secret}) }) {
			t.Errorf("creating %s did not enqueue the Broker", name)
		}
		if !passes(func(p predicate.Predicate) bool {
			return p.Update(event.UpdateEvent{ObjectOld: secret, ObjectNew: tokenSecret(name, "u")})
		}) {
			t.Errorf("updating %s did not enqueue the Broker", name)
		}
		// While a Secret that another controller owns is missing, a reconcile
		// would replace it with a random token.
		if passes(func(p predicate.Predicate) bool { return p.Delete(event.DeleteEvent{Object: secret}) }) {
			t.Errorf("deleting %s enqueued the Broker", name)
		}
	}
	other := tokenSecret(testOtherSecretName, "t")
	if passes(func(p predicate.Predicate) bool { return p.Create(event.CreateEvent{Object: other}) }) {
		t.Errorf("creating another Secret enqueued the Broker")
	}
}

func TestReconcileMeshsyncRestartsMeshSyncWhenTheTokenChanges(t *testing.T) {
	ctx := context.Background()
	meshsync := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace, UID: "meshsync-uid"},
		Spec: v1alpha1.MeshSyncSpec{Broker: v1alpha1.MeshsyncBroker{
			Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName, Namespace: testMesheryNamespace},
		}},
	}
	var applied *v1.Deployment
	c := recordApplies(t, &applied, meshsync, tokenSecret(brokerpackage.AuthSecretName, "t-one"))
	r := &MeshSyncReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard()}
	podHash := func() string {
		t.Helper()
		applied = nil
		if err := r.reconcileMeshsync(ctx, meshsync); err != nil {
			t.Fatalf("reconcileMeshsync: %v", err)
		}
		if applied == nil {
			t.Fatal("reconcileMeshsync applied no Deployment")
		}
		return applied.Spec.Template.Annotations[brokerpackage.AuthHashAnnotation]
	}

	if first, want := podHash(), brokerpackage.AuthHash([]byte("t-one")); first != want {
		t.Fatalf("MeshSync pod template hash = %q, want %q", first, want)
	}
	setToken(t, c, brokerpackage.AuthSecretName, "t-two")
	if second, want := podHash(), brokerpackage.AuthHash([]byte("t-two")); second != want {
		t.Errorf("after the token changed, MeshSync pod template hash = %q, want %q", second, want)
	}

	// Without token auth there is nothing to follow.
	if err := c.Delete(ctx, tokenSecret(brokerpackage.AuthSecretName, "")); err != nil {
		t.Fatal(err)
	}
	if got := podHash(); got != "" {
		t.Errorf("without a token, MeshSync pod template hash = %q, want none", got)
	}
}
