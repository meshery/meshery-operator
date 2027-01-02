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
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/meshery/meshery-operator/api/v1alpha1"
	mesheryv1alpha2 "github.com/meshery/meshery-operator/api/v1alpha2"
	brokerpackage "github.com/meshery/meshery-operator/pkg/broker"
	meshsyncpackage "github.com/meshery/meshery-operator/pkg/meshsync"
	meshkiterrors "github.com/meshery/meshkit/errors"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	types "k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testMsExplicit         = "ms-explicit"
	testMsDefaulted        = "ms-defaulted"
	testMsCrossNs          = "ms-cross-ns"
	testMsOtherNsDefaulted = "ms-other-ns-defaulted"
	testMsNoNative         = "ms-no-native"
)

var _ = Describe("The test cases for customize resource: MeshSync's controller ", func() {

	var (
		namespace string
		ctx       context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("Testing meshSync's nothing found logic", func() {
		It("Getting meshSync resource should be failing", func() {
			namespace = defaultNamespace
			meshSync := &v1alpha1.MeshSync{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, meshSync)
			Expect(err).To(HaveOccurred())
		})
	})

	It("Creating a meshSync resource", func() {
		namespace = defaultNamespace
		meshSync := &v1alpha1.MeshSync{
			TypeMeta: metav1.TypeMeta{
				APIVersion: testAPIVersion,
				Kind:       testMeshSyncKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultNamespace,
				Namespace: namespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Size: 1,
			}}

		Expect(k8sClient.Create(ctx, meshSync)).Should(Succeed())
	})

	It("Getting meshSync resource should be successful", func() {
		namespace = defaultNamespace
		meshSync := &v1alpha1.MeshSync{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, meshSync)
		Expect(err).ToNot(HaveOccurred())
		Expect(meshSync.Spec.Size).To(Equal(int32(1)))
	})

	It("Updating meshSync resource should be successful", func() {
		namespace = defaultNamespace
		Eventually(func() error {
			meshSync := &v1alpha1.MeshSync{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, meshSync)
			if err != nil {
				return err
			}
			meshSync.Spec.Size = 2
			return k8sClient.Update(ctx, meshSync)
		}, "10s", "100ms").Should(Succeed())

		By("Checking if the meshSync resource is updated")
		meshSync := &v1alpha1.MeshSync{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, meshSync)
		Expect(err).ToNot(HaveOccurred())
		Expect(meshSync.Spec.Size).To(Equal(int32(2)))
	})

	Context("Testing MeshSync's Cleanup logic", func() {
		It("Deleting meshSync resource should be succeeding", func() {
			namespace = defaultNamespace
			meshSync := &v1alpha1.MeshSync{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, meshSync)
			Expect(err).ToNot(HaveOccurred())
			Expect(meshSync.GetFinalizers()).ShouldNot(ContainElement(meshsyncFinalizer))
			Expect(k8sClient.Delete(ctx, meshSync)).Should(Succeed())
		})
	})

})

func setupMeshSyncTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := k8sscheme.AddToScheme(s); err != nil {
		t.Fatalf("failed to add k8s scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add v1alpha1 scheme: %v", err)
	}
	if err := mesheryv1alpha2.AddToScheme(s); err != nil {
		t.Fatalf("failed to add v1alpha2 scheme: %v", err)
	}
	return s
}

func TestMeshSyncReconcileBrokerConfig(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	t.Run("RemovedBroker", func(t *testing.T) {
		r := &MeshSyncReconciler{}
		m := &v1alpha1.MeshSync{Status: v1alpha1.MeshSyncStatus{PublishingTo: testNatsURL}}
		if err := r.reconcileBrokerConfig(context.Background(), m); err != nil {
			t.Fatalf("reconcileBrokerConfig: %v", err)
		}
		if m.Status.PublishingTo != "" {
			t.Errorf("PublishingTo still points to the removed broker: %q", m.Status.PublishingTo)
		}
	})

	t.Run("SuccessWithExplicitNamespace", func(t *testing.T) {
		broker := &v1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testBrokerName,
				Namespace: testMesheryNamespace,
			},
		}
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: testMesheryNamespace,
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: testNatsClusterIP,
				Ports: []corev1.ServicePort{
					{Name: testNatsClientPort, Port: 4222},
				},
			},
		}
		meshsync := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name:      testBrokerName,
						Namespace: testMesheryNamespace,
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, service, meshsync).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		err := r.reconcileBrokerConfig(context.Background(), meshsync)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expectedURL := testNatsURL
		if meshsync.Status.PublishingTo != expectedURL {
			t.Errorf("PublishingTo = %q, want %q", meshsync.Status.PublishingTo, expectedURL)
		}
	})

	t.Run("SuccessWithDefaultedNamespace", func(t *testing.T) {
		broker := &v1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testBrokerName,
				Namespace: testMesheryNamespace,
			},
		}
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: testMesheryNamespace,
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: testNatsClusterIP,
				Ports: []corev1.ServicePort{
					{Name: testNatsClientPort, Port: 4222},
				},
			},
		}
		// Notice: native.Namespace is omitted ("")
		meshsync := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name: testBrokerName,
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, service, meshsync).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		err := r.reconcileBrokerConfig(context.Background(), meshsync)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expectedURL := testNatsURL
		if meshsync.Status.PublishingTo != expectedURL {
			t.Errorf("PublishingTo = %q, want %q", meshsync.Status.PublishingTo, expectedURL)
		}
	})

	t.Run("SuccessWithNamespaceOnlyReference", func(t *testing.T) {
		// When spec.broker.native.name is omitted but namespace is specified,
		// the controller skips fetching a named Broker CR and derives the endpoint
		// directly from the meshery-nats Service in that namespace.
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: "custom-broker-ns",
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: "10.96.0.25",
				Ports: []corev1.ServicePort{
					{Name: testNatsClientPort, Port: 4222},
				},
			},
		}
		meshsync := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Namespace: "custom-broker-ns",
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service, meshsync).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		err := r.reconcileBrokerConfig(context.Background(), meshsync)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expectedURL := "nats://10.96.0.25:4222"
		if meshsync.Status.PublishingTo != expectedURL {
			t.Errorf("PublishingTo = %q, want %q", meshsync.Status.PublishingTo, expectedURL)
		}
	})
}

func TestMeshSyncReconcileBrokerConfigNilKubeConfig(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	tests := []struct {
		name      string
		svcSpec   corev1.ServiceSpec
		svcStatus corev1.ServiceStatus
	}{
		{
			name: "ClusterIP with nil KubeConfig",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeClusterIP,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}},
			},
		},
		{
			name: "NodePort with nil KubeConfig",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeNodePort,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222, NodePort: 30422}},
			},
		},
		{
			name: "LoadBalancer with nil KubeConfig",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeLoadBalancer,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}},
			},
			svcStatus: corev1.ServiceStatus{
				LoadBalancer: corev1.LoadBalancerStatus{
					Ingress: []corev1.LoadBalancerIngress{{IP: "203.0.113.11"}},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broker := &v1alpha1.Broker{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
			}
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      natsObjectName,
					Namespace: testMesheryNamespace,
				},
				Spec:   tc.svcSpec,
				Status: tc.svcStatus,
			}
			meshsync := &v1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testMeshSyncName,
					Namespace: testMesheryNamespace,
				},
				Spec: v1alpha1.MeshSyncSpec{
					Broker: v1alpha1.MeshsyncBroker{
						Native: v1alpha1.NativeMeshsyncBroker{
							Name:      testBrokerName,
							Namespace: testMesheryNamespace,
						},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, service, meshsync).Build()
			r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

			if err := r.reconcileBrokerConfig(context.Background(), meshsync); err != nil {
				t.Fatalf("reconcileBrokerConfig with nil KubeConfig failed: %v", err)
			}
			if meshsync.Status.PublishingTo != testNatsURL {
				t.Errorf("PublishingTo = %q, want %q", meshsync.Status.PublishingTo, testNatsURL)
			}
		})
	}
}

// TestMeshSyncReconcileBrokerConfigOverrides covers the override, not-found,
// and custom-URL paths. It is split from TestMeshSyncReconcileBrokerConfig so
// neither function exceeds the cyclop complexity limit.
func TestMeshSyncReconcileBrokerConfigOverrides(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	const (
		testCustomEndpointURL  = "nats://custom-endpoint:4222"
		testCustomOverrideHost = "custom-nats.corp.internal:4222"
	)

	t.Run("EndpointResolutionPreservesExternalEndpointOverride", func(t *testing.T) {
		broker := &v1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testOverrideBroker,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.BrokerSpec{
				Service: v1alpha1.BrokerServiceSpec{
					ExternalEndpointOverride: testCustomOverrideHost,
				},
			},
		}
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: testMesheryNamespace,
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: testNatsClusterIP,
				Ports: []corev1.ServicePort{
					{Name: testNatsClientPort, Port: 4222},
				},
			},
		}
		meshsync := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name:      testOverrideBroker,
						Namespace: testMesheryNamespace,
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, service, meshsync).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		// Fetch the broker using the reconciler's lookup logic to verify the fetched struct retains spec
		fetched := &v1alpha1.Broker{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: testOverrideBroker, Namespace: testMesheryNamespace}, fetched); err != nil {
			t.Fatalf("failed to fetch broker: %v", err)
		}
		if err := brokerpackage.GetEndpoint(context.Background(), fetched, c, r.KubeConfig.Host); err != nil {
			t.Fatalf("GetEndpoint failed: %v", err)
		}
		if fetched.Status.Endpoint.External != testCustomOverrideHost {
			t.Errorf("External endpoint override = %q, want %q", fetched.Status.Endpoint.External, testCustomOverrideHost)
		}

		// Also verify reconcileBrokerConfig succeeds on this resource
		if err := r.reconcileBrokerConfig(context.Background(), meshsync); err != nil {
			t.Fatalf("reconcileBrokerConfig failed: %v", err)
		}
		if meshsync.Status.PublishingTo != testNatsURL {
			t.Errorf("PublishingTo = %q, want %q", meshsync.Status.PublishingTo, testNatsURL)
		}
	})

	t.Run("BrokerNotFoundReturnsErrGetBroker", func(t *testing.T) {
		// Even if a leftover meshery-nats service exists, the controller must
		// verify the Broker CR itself and return ErrGetBroker when absent.
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: testMesheryNamespace,
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: testNatsClusterIP,
			},
		}
		meshsync := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name:      "missing-broker",
						Namespace: testMesheryNamespace,
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service, meshsync).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		err := r.reconcileBrokerConfig(context.Background(), meshsync)
		if err == nil {
			t.Fatal("expected error for non-existent broker, got nil")
		}
		if code := meshkiterrors.GetCode(err); code != ErrGetBrokerCode {
			t.Errorf("error code = %q, want %q (err: %v)", code, ErrGetBrokerCode, err)
		}
	})

	t.Run("CustomBrokerURL", func(t *testing.T) {
		meshsync := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: testMesheryNamespace,
			},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Custom: v1alpha1.CustomMeshsyncBroker{
						URL: testCustomEndpointURL,
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(meshsync).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

		err := r.reconcileBrokerConfig(context.Background(), meshsync)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if meshsync.Status.PublishingTo != testCustomEndpointURL {
			t.Errorf("PublishingTo = %q, want %q", meshsync.Status.PublishingTo, testCustomEndpointURL)
		}
	})
}

func TestMeshSyncEnsureBrokerTokenSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	t.Run("NoNativeBroker", func(t *testing.T) {
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if secretName != "" {
			t.Errorf("secretName = %q, want empty", secretName)
		}
	})

	t.Run("CustomBrokerURLWithNativeSetReturnsEmpty", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: testMesheryNamespace,
			},
			Data: map[string][]byte{natsTokenSecretKey: []byte("test-token")},
		}
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name:      testBrokerName,
						Namespace: testMesheryNamespace,
					},
					Custom: v1alpha1.CustomMeshsyncBroker{
						URL: "nats://external-nats.corp.internal:4222",
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if secretName != "" {
			t.Errorf("secretName = %q, want empty when custom URL is configured", secretName)
		}
	})

	t.Run("SameNamespaceExplicit", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: testMesheryNamespace,
			},
			Data: map[string][]byte{natsTokenSecretKey: []byte("test-token")},
		}
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name:      testBrokerName,
						Namespace: testMesheryNamespace,
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if secretName != brokerpackage.AuthSecretName {
			t.Errorf("secretName = %q, want %q", secretName, brokerpackage.AuthSecretName)
		}
	})

	t.Run("SameNamespaceDefaulted", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: testMesheryNamespace,
			},
			Data: map[string][]byte{natsTokenSecretKey: []byte("test-token")},
		}
		// Namespace omitted in native
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name: testBrokerName,
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if secretName != brokerpackage.AuthSecretName {
			t.Errorf("secretName = %q, want %q", secretName, brokerpackage.AuthSecretName)
		}
	})

	t.Run("TokenAuthNotInUse", func(t *testing.T) {
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace},
			Spec: v1alpha1.MeshSyncSpec{
				Broker: v1alpha1.MeshsyncBroker{
					Native: v1alpha1.NativeMeshsyncBroker{
						Name:      testBrokerName,
						Namespace: testMesheryNamespace,
					},
				},
			},
		}
		// Secret does not exist
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if secretName != "" {
			t.Errorf("secretName = %q, want empty", secretName)
		}
	})
}

func TestMeshSyncEnsureBrokerTokenSecretCrossNamespace(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	tokenVal := []byte("cross-ns-token")
	srcSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerpackage.AuthSecretName,
			Namespace: testMesheryNamespace,
		},
		Data: map[string][]byte{authTokenKey: tokenVal},
	}
	m := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testSyncName,
			Namespace: testOtherNamespace,
			UID:       types.UID("test-meshsync-uid"),
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret, m).Build()
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if secretName != brokerpackage.AuthSecretName {
		t.Errorf("secretName = %q, want %q", secretName, brokerpackage.AuthSecretName)
	}

	mirrored := &corev1.Secret{}
	mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testOtherNamespace}
	if err := c.Get(context.Background(), mirrorKey, mirrored); err != nil {
		t.Fatalf("failed to get mirrored secret in %s: %v", testOtherNamespace, err)
	}
	if string(mirrored.Data[authTokenKey]) != string(tokenVal) {
		t.Errorf("token = %q, want %q", string(mirrored.Data[authTokenKey]), string(tokenVal))
	}
	ownerRef := metav1.GetControllerOf(mirrored)
	if ownerRef == nil {
		t.Fatal("mirrored secret missing controller owner reference")
	}
	if ownerRef.Name != testSyncName || ownerRef.UID != m.UID {
		t.Errorf("ownerRef = %+v, want controller owner pointing to %s", ownerRef, testSyncName)
	}
}

const testStaleToken = "stale-token"

func TestMeshSyncEnsureBrokerTokenSecretCleansUpMirroredSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testOtherNamespace}
	msUID := types.UID("test-meshsync-cleanup-uid")
	brokerUID := types.UID("test-local-broker-uid")
	isController := true

	tests := []struct {
		localBroker       *v1alpha1.Broker
		broker            v1alpha1.MeshsyncBroker
		name              string
		ownerKind         string
		ownerName         string
		ownerUID          types.UID
		expectOwnerKind   string
		expectOwnerUID    types.UID
		expectTokenSecret string
		expectExists      bool
	}{
		{
			name: "CustomURLDeletesOwnedMirror",
			broker: v1alpha1.MeshsyncBroker{
				Custom: v1alpha1.CustomMeshsyncBroker{URL: testNatsURL},
			},
			ownerKind: testMeshSyncKind,
			ownerName: testSyncName,
			ownerUID:  msUID,
		},
		{
			name:      "UnsetBrokerDeletesOwnedMirror",
			broker:    v1alpha1.MeshsyncBroker{},
			ownerKind: testMeshSyncKind,
			ownerName: testSyncName,
			ownerUID:  msUID,
		},
		{
			name: "SameNamespaceDeletesOwnedMirror",
			broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName},
			},
			ownerKind: testMeshSyncKind,
			ownerName: testSyncName,
			ownerUID:  msUID,
		},
		{
			name: "MissingSourceSecretDeletesOwnedMirror",
			broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName, Namespace: testMesheryNamespace},
			},
			ownerKind: testMeshSyncKind,
			ownerName: testSyncName,
			ownerUID:  msUID,
		},
		{
			name: "PreservesBrokerOwnedSecretInNamespace",
			broker: v1alpha1.MeshsyncBroker{
				Custom: v1alpha1.CustomMeshsyncBroker{URL: testNatsURL},
			},
			ownerKind:       testBrokerKind,
			ownerName:       testBrokerName,
			ownerUID:        brokerUID,
			expectExists:    true,
			expectOwnerKind: testBrokerKind,
			expectOwnerUID:  brokerUID,
		},
		{
			name: "LocalBrokerPreservesTokenViaOwnershipHandoff",
			broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName},
			},
			ownerKind: testMeshSyncKind,
			ownerName: testSyncName,
			ownerUID:  msUID,
			localBroker: &v1alpha1.Broker{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testBrokerName,
					Namespace: testOtherNamespace,
					UID:       brokerUID,
				},
			},
			expectExists:      true,
			expectOwnerKind:   testBrokerKind,
			expectOwnerUID:    brokerUID,
			expectTokenSecret: brokerpackage.AuthSecretName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &v1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testSyncName,
					Namespace: testOtherNamespace,
					UID:       msUID,
				},
				Spec: v1alpha1.MeshSyncSpec{
					Broker: tt.broker,
				},
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      brokerpackage.AuthSecretName,
					Namespace: testOtherNamespace,
					UID:       types.UID("test-mirror-secret-uid"),
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: v1alpha1.GroupVersion.String(),
						Kind:       tt.ownerKind,
						Name:       tt.ownerName,
						UID:        tt.ownerUID,
						Controller: &isController,
					}},
				},
				Data: map[string][]byte{authTokenKey: []byte(testStaleToken)},
			}
			objs := []client.Object{m, secret}
			if tt.localBroker != nil {
				objs = append(objs, tt.localBroker)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

			secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if secretName != tt.expectTokenSecret {
				t.Errorf("secretName = %q, want %q", secretName, tt.expectTokenSecret)
			}

			got := &corev1.Secret{}
			getErr := c.Get(context.Background(), mirrorKey, got)
			if !tt.expectExists {
				if !apierrors.IsNotFound(getErr) {
					t.Errorf("expected mirrored secret to be deleted, got err: %v", getErr)
				}
				return
			}
			if getErr != nil {
				t.Fatalf("expected secret to remain, got err: %v", getErr)
			}
			if string(got.Data[authTokenKey]) != testStaleToken {
				t.Errorf("token = %q, want %q preserved", string(got.Data[authTokenKey]), testStaleToken)
			}
			ctrlRef := metav1.GetControllerOf(got)
			if ctrlRef == nil || ctrlRef.Kind != tt.expectOwnerKind || ctrlRef.UID != tt.expectOwnerUID {
				t.Errorf("controller ownerRef = %+v, want %s/%s", ctrlRef, tt.expectOwnerKind, tt.expectOwnerUID)
			}
		})
	}
}

func TestMeshSyncReconcileBrokerConfigCleansUpMirrorBeforeEndpointFailure(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testOtherNamespace}
	msUID := types.UID("test-meshsync-early-cleanup-uid")
	isController := true

	tests := []struct {
		name   string
		broker v1alpha1.MeshsyncBroker
	}{
		{
			name: "MissingSameNamespaceBrokerStillDeletesOwnedMirror",
			broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName},
			},
		},
		{
			name: "DeletedCrossNamespaceSourceSecretAndServiceStillDeletesOwnedMirror",
			broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Namespace: testMesheryNamespace},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &v1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testSyncName,
					Namespace: testOtherNamespace,
					UID:       msUID,
				},
				Spec: v1alpha1.MeshSyncSpec{
					Broker: tt.broker,
				},
			}
			mirror := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      brokerpackage.AuthSecretName,
					Namespace: testOtherNamespace,
					UID:       types.UID("test-early-mirror-uid"),
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: v1alpha1.GroupVersion.String(),
						Kind:       testMeshSyncKind,
						Name:       testSyncName,
						UID:        msUID,
						Controller: &isController,
					}},
				},
				Data: map[string][]byte{authTokenKey: []byte(testStaleToken)},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(m, mirror).Build()
			r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

			if err := r.reconcileBrokerConfig(context.Background(), m); err == nil {
				t.Fatal("expected broker/endpoint lookup error, got nil")
			}
			if err := c.Get(context.Background(), mirrorKey, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Errorf("expected mirrored secret to be deleted before endpoint error, got err: %v", err)
			}
		})
	}
}

func TestMeshSyncEnsureBrokerTokenSecretDoesNotOverwriteHandedOffSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testOtherNamespace}
	msUID := types.UID("test-meshsync-handoff-restore-uid")
	brokerUID := types.UID("test-broker-handoff-restore-uid")
	isController := true
	const handedOffToken = "handed-off-token"

	m := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testSyncName,
			Namespace: testOtherNamespace,
			UID:       msUID,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
			},
		},
	}
	localBroker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testBrokerName,
			Namespace: testOtherNamespace,
			UID:       brokerUID,
		},
	}
	mirror := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerpackage.AuthSecretName,
			Namespace: testOtherNamespace,
			UID:       types.UID("test-mirror-handoff-uid"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       testMeshSyncKind,
				Name:       testSyncName,
				UID:        msUID,
				Controller: &isController,
			}},
		},
		Data: map[string][]byte{authTokenKey: []byte(handedOffToken)},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(m, localBroker, mirror).Build()
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
	if err != nil {
		t.Fatalf("handoff reconcile failed: %v", err)
	}
	if secretName != "" {
		t.Errorf("secretName = %q, want empty while source Secret is missing", secretName)
	}

	restoredSrc := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerpackage.AuthSecretName,
			Namespace: testMesheryNamespace,
		},
		Data: map[string][]byte{authTokenKey: []byte("restored-source-token")},
	}
	if createErr := c.Create(context.Background(), restoredSrc); createErr != nil {
		t.Fatalf("create restored source Secret: %v", createErr)
	}

	secretName, err = r.ensureBrokerTokenSecret(context.Background(), m)
	if err == nil {
		t.Fatal("expected error when attempting to mirror over Broker-controlled Secret, got nil")
	}
	if secretName != "" {
		t.Errorf("secretName = %q, want empty on mirror ownership conflict", secretName)
	}

	got := &corev1.Secret{}
	if err := c.Get(context.Background(), mirrorKey, got); err != nil {
		t.Fatalf("get Secret after source restore: %v", err)
	}
	if string(got.Data[authTokenKey]) != handedOffToken {
		t.Errorf("token = %q, want %q preserved", string(got.Data[authTokenKey]), handedOffToken)
	}
	if len(got.OwnerReferences) != 1 {
		t.Fatalf("OwnerReferences count = %d, want 1 (%+v)", len(got.OwnerReferences), got.OwnerReferences)
	}
	ctrlRef := metav1.GetControllerOf(got)
	if ctrlRef == nil || ctrlRef.Kind != testBrokerKind || ctrlRef.UID != brokerUID {
		t.Errorf("controller ownerRef = %+v, want %s/%s", ctrlRef, testBrokerKind, brokerUID)
	}
}

func TestMeshSyncEnsureBrokerTokenSecretMissingToken(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	tests := []struct {
		secretData map[string][]byte
		name       string
		crossNs    bool
	}{
		{
			secretData: map[string][]byte{},
			name:       "SameNamespaceEmptyData",
			crossNs:    false,
		},
		{
			secretData: map[string][]byte{authTokenKey: []byte("")},
			name:       "SameNamespaceEmptyTokenValue",
			crossNs:    false,
		},
		{
			secretData: map[string][]byte{"other-key": []byte("some-value")},
			name:       "CrossNamespaceMissingTokenKey",
			crossNs:    true,
		},
		{
			secretData: nil,
			name:       "CrossNamespaceNilData",
			crossNs:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetNs := testMesheryNamespace
			if tt.crossNs {
				targetNs = testOtherNamespace
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      brokerpackage.AuthSecretName,
					Namespace: testMesheryNamespace,
				},
				Data: tt.secretData,
			}
			m := &v1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testSyncName,
					Namespace: targetNs,
					UID:       types.UID("test-ms-token-uid"),
				},
				Spec: v1alpha1.MeshSyncSpec{
					Broker: v1alpha1.MeshsyncBroker{
						Native: v1alpha1.NativeMeshsyncBroker{
							Name:      testBrokerName,
							Namespace: testMesheryNamespace,
						},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, m).Build()
			r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

			secretName, err := r.ensureBrokerTokenSecret(context.Background(), m)
			if err == nil {
				t.Fatal("expected error for tokenless auth Secret, got nil")
			}
			if code := meshkiterrors.GetCode(err); code != ErrAuthSecretMissingTokenCode {
				t.Errorf("error code = %q, want %q (err: %v)", code, ErrAuthSecretMissingTokenCode, err)
			}
			if secretName != "" {
				t.Errorf("secretName = %q, want empty", secretName)
			}

			if tt.crossNs {
				mirror := &corev1.Secret{}
				mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testOtherNamespace}
				if getErr := c.Get(context.Background(), mirrorKey, mirror); !apierrors.IsNotFound(getErr) {
					t.Errorf("expected mirrored secret to not exist, got err: %v", getErr)
				}
			}
		})
	}
}

// TestMeshSyncFailuresAreReportedOnReady verifies broker config, workload apply,
// and health failures set Ready=False with the reason and the structured error,
// rather than the contradictory Failed=False condition earlier releases wrote
// ("not failed", with a failure message), and that a leftover Failed condition is dropped.
func TestMeshSyncFailuresAreReportedOnReady(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	newMeshSync := func() *v1alpha1.MeshSync {
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace, UID: "meshsync-status-uid"},
			Spec:       v1alpha1.MeshSyncSpec{Size: 1},
		}
		m.Status.Conditions = []metav1.Condition{{
			Type: legacyFailedCondition, Status: metav1.ConditionFalse, Reason: "HealthCheckFailed",
			Message: "Meshsync health check failed", LastTransitionTime: metav1.Now(),
		}}
		return m
	}
	assertReadyFalse := func(t *testing.T, c client.Client, wantReason string, returned error) {
		t.Helper()
		if returned == nil {
			t.Fatal("expected the step to fail")
		}
		current := &v1alpha1.MeshSync{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: testSyncName, Namespace: testMesheryNamespace}, current); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != wantReason {
			t.Fatalf("Ready condition = %+v, want False/%s", ready, wantReason)
		}
		if !strings.Contains(ready.Message, returned.Error()) {
			t.Errorf("Ready message %q must carry the structured error %q", ready.Message, returned.Error())
		}
		if failed := meta.FindStatusCondition(current.Status.Conditions, legacyFailedCondition); failed != nil {
			t.Errorf("the legacy %s condition must be dropped, found %+v", legacyFailedCondition, failed)
		}
	}

	t.Run("health check failure", func(t *testing.T) {
		m := newMeshSync()
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.MeshSync{}).WithObjects(m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
		err := r.checkMeshsyncHealth(context.Background(), m)
		assertReadyFalse(t, c, "HealthCheckFailed", err)
	})

	t.Run("workload apply failure", func(t *testing.T) {
		m := newMeshSync()
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.MeshSync{}).WithObjects(m).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Apply: func(_ context.Context, _ client.WithWatch, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, m.Name, nil)
			},
		})
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
		_, err := r.deployMeshsyncResources(context.Background(), logr.Discard(), m)
		assertReadyFalse(t, c, "ReconciliationFailed", err)
	})

	t.Run("broker config failure", func(t *testing.T) {
		m := newMeshSync()
		m.Spec.Broker.Native = v1alpha1.NativeMeshsyncBroker{
			Name:      "missing-broker",
			Namespace: testMesheryNamespace,
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.MeshSync{}).WithObjects(m).Build()
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}
		_, err := r.performReconciliation(context.Background(), logr.Discard(), m)
		assertReadyFalse(t, c, "BrokerConfigFailed", err)
	})
}

// TestMeshSyncReconcileAppliesServiceAccount verifies the Deployment the
// controller applies runs under the ServiceAccount resolved at startup, and
// under the legacy default when none was configured.
func TestMeshSyncReconcileAppliesServiceAccount(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	for configured, want := range map[string]string{
		"":                 meshsyncpackage.LegacyServiceAccountName,
		"meshery-meshsync": "meshery-meshsync",
	} {
		t.Run("configured="+configured, func(t *testing.T) {
			m := &v1alpha1.MeshSync{ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace, UID: "meshsync-identity-uid"}}
			var applied *appsv1.Deployment
			c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(m).Build(), interceptor.Funcs{
				Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
					var err error
					applied, err = deploymentFromApply(obj)
					return err
				},
			})
			r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), ServiceAccountName: configured}
			if err := r.reconcileMeshsync(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if applied == nil {
				t.Fatal("no Deployment was applied")
			}
			if got := applied.Spec.Template.Spec.ServiceAccountName; got != want {
				t.Errorf("applied serviceAccountName = %q, want %q", got, want)
			}
		})
	}
}

func TestMeshSyncMeshsyncsForBroker(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	// MeshSync 1: explicit namespace
	msExplicit := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMsExplicit,
			Namespace: testMesheryNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
			},
		},
	}
	// MeshSync 2: omitted namespace (defaults to meshery)
	msDefaulted := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMsDefaulted,
			Namespace: testMesheryNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name: testBrokerName,
				},
			},
		},
	}
	// MeshSync 3: explicit cross-namespace reference (in other-namespace referencing meshery/test-broker)
	msCrossNamespace := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMsCrossNs,
			Namespace: testOtherNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
			},
		},
	}
	// MeshSync 4: defaulted broker reference in another namespace (must NOT match meshery/test-broker)
	msOtherNsDefaulted := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMsOtherNsDefaulted,
			Namespace: testOtherNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name: testBrokerName,
				},
			},
		},
	}
	// MeshSync 5: other broker name in same namespace
	msOther := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ms-other",
			Namespace: testMesheryNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name:      "other-broker",
					Namespace: testMesheryNamespace,
				},
			},
		},
	}
	// MeshSync 6: namespace-only consumer in meshery (matches meshery/test-broker)
	msNamespaceOnly := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ms-ns-only",
			Namespace: testMesheryNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Namespace: testMesheryNamespace,
				},
			},
		},
	}
	// MeshSync 7: namespace-only consumer in other-namespace (must NOT match meshery/test-broker)
	msOtherNsNamespaceOnly := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ms-other-ns-only",
			Namespace: testOtherNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Namespace: testOtherNamespace,
				},
			},
		},
	}
	// MeshSync 8: consumer with no native broker configured (must NOT match meshery/test-broker)
	msNoNative := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMsNoNative,
			Namespace: testMesheryNamespace,
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(msExplicit, msDefaulted, msCrossNamespace, msOtherNsDefaulted, msOther, msNamespaceOnly, msOtherNsNamespaceOnly, msNoNative).Build()
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	t.Run("MatchesV1alpha1BrokerAndResolvesDefaultedNamespace", func(t *testing.T) {
		broker := &v1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testBrokerName,
				Namespace: testMesheryNamespace,
			},
		}

		reqs := r.meshsyncsForBroker(context.Background(), broker)
		if len(reqs) != 4 {
			t.Fatalf("expected 4 reconcile requests, got %d: %+v", len(reqs), reqs)
		}
		matched := map[types.NamespacedName]bool{}
		for _, req := range reqs {
			matched[req.NamespacedName] = true
		}
		expectedRequests := []struct {
			name      string
			namespace string
			desc      string
			want      bool
		}{
			{testMsExplicit, testMesheryNamespace, "missing request for ms-explicit in meshery", true},
			{testMsDefaulted, testMesheryNamespace, "missing request for ms-defaulted in meshery", true},
			{testMsCrossNs, testOtherNamespace, "missing request for ms-cross-ns in other-namespace", true},
			{"ms-ns-only", testMesheryNamespace, "missing request for ms-ns-only in meshery", true},
			{testMsOtherNsDefaulted, testOtherNamespace, "unexpected request for ms-other-ns-defaulted; namespace isolation was violated", false},
			{"ms-other-ns-only", testOtherNamespace, "unexpected request for ms-other-ns-only; namespace isolation was violated", false},
			{testMsNoNative, testMesheryNamespace, "unexpected request for ms-no-native; unconfigured native broker was matched", false},
		}
		for _, tc := range expectedRequests {
			if matched[types.NamespacedName{Name: tc.name, Namespace: tc.namespace}] != tc.want {
				t.Errorf("%s", tc.desc)
			}
		}
	})

	t.Run("MatchesV1alpha2StorageVersionBroker", func(t *testing.T) {
		brokerHub := &mesheryv1alpha2.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testBrokerName,
				Namespace: testMesheryNamespace,
			},
		}

		reqs := r.meshsyncsForBroker(context.Background(), brokerHub)
		if len(reqs) != 4 {
			t.Fatalf("expected 4 reconcile requests for v1alpha2 broker, got %d", len(reqs))
		}
	})

	t.Run("NonMatchingBrokerReturnsEmpty", func(t *testing.T) {
		broker := &v1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "unreferenced-broker",
				Namespace: "unreferenced-namespace",
			},
		}

		reqs := r.meshsyncsForBroker(context.Background(), broker)
		if len(reqs) != 0 {
			t.Errorf("expected 0 reconcile requests, got %d", len(reqs))
		}
	})

	t.Run("NilAndEmptyReturnNil", func(t *testing.T) {
		if reqs := r.meshsyncsForBroker(context.Background(), nil); reqs != nil {
			t.Errorf("expected nil for nil obj, got %+v", reqs)
		}
		emptyBroker := &v1alpha1.Broker{}
		if reqs := r.meshsyncsForBroker(context.Background(), emptyBroker); reqs != nil {
			t.Errorf("expected nil for empty broker name, got %+v", reqs)
		}
	})
}

func TestMeshSyncMeshsyncsForAuthSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	msExplicit := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testMsExplicit, Namespace: testMesheryNamespace},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName, Namespace: testMesheryNamespace},
			},
		},
	}
	msDefaulted := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testMsDefaulted, Namespace: testMesheryNamespace},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName},
			},
		},
	}
	msCrossNamespace := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testMsCrossNs, Namespace: testOtherNamespace},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName, Namespace: testMesheryNamespace},
			},
		},
	}
	msOtherNsDefaulted := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testMsOtherNsDefaulted, Namespace: testOtherNamespace},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: testBrokerName},
			},
		},
	}
	msNoNative := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testMsNoNative, Namespace: testMesheryNamespace},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(msExplicit, msDefaulted, msCrossNamespace, msOtherNsDefaulted, msNoNative).Build()
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	t.Run("MatchesAuthSecretAndEnqueuesConsumers", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: testMesheryNamespace,
			},
		}
		reqs := r.meshsyncsForAuthSecret(context.Background(), secret)
		if len(reqs) != 3 {
			t.Fatalf("expected 3 reconcile requests for auth secret in %s, got %d: %+v", testMesheryNamespace, len(reqs), reqs)
		}
		matched := map[types.NamespacedName]bool{}
		for _, req := range reqs {
			matched[req.NamespacedName] = true
		}
		expected := []struct {
			desc      string
			name      string
			namespace string
			want      bool
		}{
			{"expected request for ms-explicit", testMsExplicit, testMesheryNamespace, true},
			{"expected request for ms-defaulted", testMsDefaulted, testMesheryNamespace, true},
			{"expected request for cross-namespace ms-cross-ns", testMsCrossNs, testOtherNamespace, true},
			{"unexpected request for ms-other-ns-defaulted", testMsOtherNsDefaulted, testOtherNamespace, false},
			{"unexpected request for ms-no-native", testMsNoNative, testMesheryNamespace, false},
		}
		for _, tc := range expected {
			if matched[types.NamespacedName{Name: tc.name, Namespace: tc.namespace}] != tc.want {
				t.Errorf("%s", tc.desc)
			}
		}
	})

	t.Run("NonMatchingSecretNameReturnsNil", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testOtherSecretName,
				Namespace: testMesheryNamespace,
			},
		}
		if reqs := r.meshsyncsForAuthSecret(context.Background(), secret); len(reqs) != 0 {
			t.Errorf("expected 0 requests for non-auth secret, got %d", len(reqs))
		}
	})

	t.Run("NilAndEmptySecretReturnNil", func(t *testing.T) {
		if reqs := r.meshsyncsForAuthSecret(context.Background(), nil); reqs != nil {
			t.Errorf("expected nil for nil obj, got %+v", reqs)
		}
		emptySecret := &corev1.Secret{}
		if reqs := r.meshsyncsForAuthSecret(context.Background(), emptySecret); reqs != nil {
			t.Errorf("expected nil for empty secret, got %+v", reqs)
		}
		noNsSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName}}
		if reqs := r.meshsyncsForAuthSecret(context.Background(), noNsSecret); reqs != nil {
			t.Errorf("expected nil for secret without namespace, got %+v", reqs)
		}
	})
}

//nolint:gosec // G101: fixture URLs test userinfo sanitization, not credentials
func TestSanitizePublishingURL(t *testing.T) {
	const cleanBrokerURL = "nats://clean-broker.corp.internal:4222"

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty input",
			input:    "",
			expected: "",
		},
		{
			name:     "clean URL without credentials",
			input:    cleanBrokerURL,
			expected: cleanBrokerURL,
		},
		{
			name:     "URL with username and password",
			input:    "nats://user:pass@clean-broker.corp.internal:4222",
			expected: cleanBrokerURL,
		},
		{
			name:     "URL with token-only userinfo",
			input:    "nats://tokenVal@clean-broker.corp.internal:4222",
			expected: cleanBrokerURL,
		},
		{
			name:     "URL with encoded credentials and special characters",
			input:    "nats://user%20name:custom%40auth!@clean-broker.corp.internal:4222",
			expected: cleanBrokerURL,
		},
		{
			name:     "URL with IPv6 host and credentials",
			input:    "nats://user:pass@[2001:db8::1]:4222",
			expected: "nats://[2001:db8::1]:4222",
		},
		{
			name:     "URL without port and credentials",
			input:    "nats://user:pass@broker.corp.internal",
			expected: "nats://broker.corp.internal",
		},
		{
			name:     "bare scheme-less URL with credentials",
			input:    "user:pass@clean-broker.corp.internal:4222",
			expected: cleanBrokerURL,
		},
		{
			name:     "bare scheme-less URL without credentials",
			input:    "clean-broker.corp.internal:4222",
			expected: cleanBrokerURL,
		},
		{
			name:     "URL with alternative scheme and credentials",
			input:    "tls://user:pass@clean-broker.corp.internal:4222",
			expected: "tls://clean-broker.corp.internal:4222",
		},
		{
			name:     "malformed URL with invalid percent escape fails closed",
			input:    "nats://user:pass@%zz:4222",
			expected: "",
		},
		{
			name:     "URL without host fails closed",
			input:    "nats://",
			expected: "",
		},
		{
			name:     "URL with credentials but empty host fails closed",
			input:    "nats://user:pass@",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizePublishingURL(tt.input)
			if got != tt.expected {
				t.Errorf("sanitizePublishingURL(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

//nolint:gosec // G101: fixture URLs test userinfo sanitization, not credentials
func TestMeshSyncReconcileBrokerConfigCustomURLSanitization(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	const (
		customURLWithUserinfo = "nats://user:pass@external-nats.corp.internal:4222"
		sanitizedURL          = "nats://external-nats.corp.internal:4222"
	)

	meshsync := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMeshSyncName,
			Namespace: testMesheryNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Custom: v1alpha1.CustomMeshsyncBroker{
					URL: customURLWithUserinfo,
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(meshsync).Build()
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

	err := r.reconcileBrokerConfig(context.Background(), meshsync)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if meshsync.Status.PublishingTo != sanitizedURL {
		t.Errorf("PublishingTo = %q, want sanitized %q", meshsync.Status.PublishingTo, sanitizedURL)
	}
}

//nolint:gosec // G101: fixture URLs test userinfo sanitization, not credentials
func TestMeshSyncReconcileBrokerConfigCustomURLPrecedence(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	const (
		customURLWithUserinfo = "nats://user:pass@external-nats.corp.internal:4222"
		sanitizedURL          = "nats://external-nats.corp.internal:4222"
	)

	meshsync := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testMeshSyncName,
			Namespace: testMesheryNamespace,
		},
		Spec: v1alpha1.MeshSyncSpec{
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
				Custom: v1alpha1.CustomMeshsyncBroker{
					URL: customURLWithUserinfo,
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(meshsync).Build()
	r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}

	err := r.reconcileBrokerConfig(context.Background(), meshsync)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if meshsync.Status.PublishingTo != sanitizedURL {
		t.Errorf("PublishingTo = %q, want sanitized %q", meshsync.Status.PublishingTo, sanitizedURL)
	}
}

func TestMeshSyncTierConfigDoesNotRollDeployment(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	reconcileAndCapture := func(m *v1alpha1.MeshSync) *appsv1.Deployment {
		t.Helper()
		var applied *appsv1.Deployment
		c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(m).Build(), interceptor.Funcs{
			Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
				var err error
				applied, err = deploymentFromApply(obj)
				return err
			},
		})
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
		if err := r.reconcileMeshsync(context.Background(), m); err != nil {
			t.Fatalf("reconcileMeshsync: %v", err)
		}
		if applied == nil {
			t.Fatal("expected Deployment to be applied")
		}
		return applied
	}

	base := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace, UID: "meshsync-tier-uid"},
		Spec:       v1alpha1.MeshSyncSpec{Size: 1},
		Status:     v1alpha1.MeshSyncStatus{PublishingTo: testNatsURL},
	}
	withTier := base.DeepCopy()
	withTier.Spec.TierConfig = &v1alpha1.MeshsyncTierConfig{
		Mode:          "tiered",
		EnabledInfra:  []string{"istio"},
		DisabledInfra: []string{"grafana-operator"},
	}

	depBefore := reconcileAndCapture(base)
	depAfter := reconcileAndCapture(withTier)

	if !reflect.DeepEqual(depBefore.Spec, depAfter.Spec) {
		t.Errorf("Deployment spec changed on TierConfig update (would trigger unnecessary rollout):\n before=%+v\n after=%+v", depBefore.Spec, depAfter.Spec)
	}
}

// deploymentFromApply decodes the Deployment sent to Client.Apply.
func deploymentFromApply(obj runtime.ApplyConfiguration) (*appsv1.Deployment, error) {
	u, ok := obj.(runtime.Unstructured)
	if !ok {
		return nil, fmt.Errorf("unexpected apply configuration %T", obj)
	}
	deployment := &appsv1.Deployment{}
	return deployment, runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), deployment)
}

func TestMeshSyncSingleStatusWriteAndConflictHandling(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	applyReadyDeployment := func(obj runtime.ApplyConfiguration) error {
		applied, ok := obj.(runtime.Unstructured)
		if !ok {
			return nil
		}
		dep := &appsv1.Deployment{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(applied.UnstructuredContent(), dep); err != nil {
			return err
		}
		dep.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(dep)
		if err != nil {
			return err
		}
		applied.SetUnstructuredContent(content)
		return nil
	}

	t.Run("performs a single status write on healthy reconciliation", func(t *testing.T) {
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testMeshSyncName, Namespace: testMesheryNamespace, Generation: 1},
			Spec: v1alpha1.MeshSyncSpec{
				Size:   1,
				Broker: v1alpha1.MeshsyncBroker{Custom: v1alpha1.CustomMeshsyncBroker{URL: testNatsURL}},
			},
		}
		dep := meshsyncpackage.GetServerObject(m, "").(*appsv1.Deployment)
		dep.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		updateCalls, patchCalls := 0, 0
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(m, &appsv1.Deployment{}).WithObjects(m, dep).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
				return applyReadyDeployment(obj)
			},
			SubResourceUpdate: func(ctx context.Context, cli client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				updateCalls++
				return cli.Status().Update(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cli client.Client, _ string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patchCalls++
				return cli.Status().Patch(ctx, obj, patch, opts...)
			},
		})
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}
		res, err := r.performReconciliation(context.Background(), logr.Discard(), m.DeepCopy())
		if err != nil || !res.IsZero() {
			t.Fatalf("performReconciliation = (%+v, %v), want zero result and nil err", res, err)
		}
		if updateCalls != 1 || patchCalls != 0 {
			t.Fatalf("status update=%d patch=%d, want 1 Update and 0 Patch", updateCalls, patchCalls)
		}
		stored := &v1alpha1.MeshSync{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(m), stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.PublishingTo != testNatsURL {
			t.Errorf("PublishingTo = %q, want %q", stored.Status.PublishingTo, testNatsURL)
		}
		if !meta.IsStatusConditionTrue(stored.Status.Conditions, meshsyncReadyCondition) {
			t.Errorf("Ready condition = %+v, want True", stored.Status.Conditions)
		}
	})

	t.Run("requeues on 409 conflict without calling patch", func(t *testing.T) {
		m := &v1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testMeshSyncName, Namespace: testMesheryNamespace, Generation: 1},
			Spec: v1alpha1.MeshSyncSpec{
				Size:   1,
				Broker: v1alpha1.MeshsyncBroker{Custom: v1alpha1.CustomMeshsyncBroker{URL: testNatsURL}},
			},
		}
		dep := meshsyncpackage.GetServerObject(m, "").(*appsv1.Deployment)
		dep.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		patchCalls := 0
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(m, &appsv1.Deployment{}).WithObjects(m, dep).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
				return applyReadyDeployment(obj)
			},
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
				return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "meshsyncs"}, obj.GetName(), nil)
			},
			SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				patchCalls++
				return nil
			},
		})
		r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: &rest.Config{}}
		res, err := r.performReconciliation(context.Background(), logr.Discard(), m.DeepCopy())
		if err != nil || res.RequeueAfter != 5*time.Second {
			t.Fatalf("performReconciliation = (%+v, %v), want RequeueAfter=5s and nil err", res, err)
		}
		if patchCalls != 0 {
			t.Errorf("patchCalls = %d, want 0 after status update conflict", patchCalls)
		}
	})
}
