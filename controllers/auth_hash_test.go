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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// NATS and MeshSync read the token from environment variables, which Kubernetes
// resolves only when a container starts. So a new token must change their pod
// templates; otherwise NATS keeps the old token and MeshSync, started with the
// new one, is refused.

// recordApplies builds a fake client that records the last applied object of
// type T and accepts every Server-Side Apply without storing it.
func recordApplies[T client.Object](t *testing.T, applied *T, objects ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(setupMeshSyncTestScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() != types.ApplyPatchType {
				return c.Patch(ctx, obj, patch, opts...)
			}
			if object, ok := obj.(T); ok {
				*applied = object.DeepCopyObject().(T)
			}
			return nil
		},
	}).Build()
}

func setToken(t *testing.T, c client.Client, token string) {
	t.Helper()
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}
	if err := c.Get(context.Background(), key, secret); err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	secret.Data = map[string][]byte{authTokenKey: []byte(token)}
	if err := c.Update(context.Background(), secret); err != nil {
		t.Fatalf("update %s: %v", key, err)
	}
}

func tokenSecret(token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace},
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
	c := recordApplies(t, &applied, broker, tokenSecret("t-one"))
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

	setToken(t, c, "t-two")
	if second, want := podHash(), brokerpackage.AuthHash([]byte("t-two")); second != want {
		t.Errorf("after the token changed, NATS pod template hash = %q, want %q", second, want)
	}

	// A deleted Secret gets a new token, which NATS must get as well.
	if err := c.Delete(ctx, tokenSecret("")); err != nil {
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

func TestReconcileMeshsyncRestartsMeshSyncWhenTheTokenChanges(t *testing.T) {
	ctx := context.Background()
	meshsync := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace, UID: "meshsync-uid"},
		Spec: v1alpha1.MeshSyncSpec{Broker: v1alpha1.MeshsyncBroker{
			Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName, Namespace: testMesheryNamespace},
		}},
	}
	var applied *v1.Deployment
	c := recordApplies(t, &applied, meshsync, tokenSecret("t-one"))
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
	setToken(t, c, "t-two")
	if second, want := podHash(), brokerpackage.AuthHash([]byte("t-two")); second != want {
		t.Errorf("after the token changed, MeshSync pod template hash = %q, want %q", second, want)
	}

	// Without token auth there is nothing to follow.
	if err := c.Delete(ctx, tokenSecret("")); err != nil {
		t.Fatal(err)
	}
	if got := podHash(); got != "" {
		t.Errorf("without a token, MeshSync pod template hash = %q, want none", got)
	}
}
