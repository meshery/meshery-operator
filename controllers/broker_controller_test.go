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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/meshery/meshery-operator/api/v1alpha1"
	brokerpackage "github.com/meshery/meshery-operator/pkg/broker"
	meshsyncpackage "github.com/meshery/meshery-operator/pkg/meshsync"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	types "k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testOldBrokerURL = "nats://old:4222"
	testNatsTokenEnv = "NATS_TOKEN"
	testBrokerURLEnv = "BROKER_URL"
	defaultNamespace = "default"
	testAPIVersion   = "meshery.io/v1alpha1"
	testBrokerKind   = "Broker"
	testMeshSyncKind = "MeshSync"
	// natsObjectName is the fixed chart-release name of the NATS StatefulSet
	// and client Service, regardless of the Broker CR's name.
	natsObjectName   = "meshery-nats"
	appLabelKey      = "app"
	brokerLabelValue = "broker"

	testExternalSecretAPIVersion = "external-secrets.io/v1beta1"
	testExternalSecretName       = "external-nats-auth"
	testExternalToken            = "t-external"
	testClientToken              = "t-client"
)

const statefulSetKind = "StatefulSet"

func TestBrokerReadyTracksStatefulSetRollout(t *testing.T) {
	const previousRevision, nextRevision = "previous", "next"
	for _, tc := range []struct {
		name            string
		current, update string
		observed        int64
		updated         int32
		staleCache      bool
		wantReady       bool
	}{
		{name: "stale StatefulSet generation", observed: 1, current: previousRevision, update: previousRevision, updated: 1},
		{name: "old pod still ready during rollout", observed: 2, current: previousRevision, update: nextRevision},
		{name: "cache still reports the previous rollout complete", observed: 1, current: previousRevision, update: previousRevision, updated: 1, staleCache: true},
		{name: "rollout complete", observed: 2, current: nextRevision, update: nextRevision, updated: 1, wantReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(k8sscheme.AddToScheme(scheme)).To(Succeed())
			g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
			broker := &v1alpha1.Broker{
				ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID, Generation: 2, Finalizers: []string{brokerFinalizer}},
				Spec:       v1alpha1.BrokerSpec{Size: 1, Version: "2.14.2-alpine"},
				Status: v1alpha1.BrokerStatus{Conditions: []metav1.Condition{{
					Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 1,
					Reason: "ReconciliationSuccessful", Message: "Broker reconciled successfully", LastTransitionTime: metav1.Now(),
				}}},
			}
			objects := []client.Object{broker, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: broker.Namespace},
				Data:       map[string][]byte{authTokenKey: []byte("test-token")},
			}}
			var appliedWorkload *v1.StatefulSet
			for _, object := range brokerpackage.GetObjects(broker) {
				if workload, ok := object.(*v1.StatefulSet); ok {
					workload.Generation = 2
					workload.Status = v1.StatefulSetStatus{
						ObservedGeneration: tc.observed, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: tc.updated,
						CurrentRevision: tc.current, UpdateRevision: tc.update,
					}
					appliedWorkload = workload.DeepCopy()
					if tc.staleCache {
						// The cached object's previous rollout is internally complete,
						// but apply returns the newer generation from the API server.
						workload.Generation = 1
					}
				}
				objects = append(objects, object.(client.Object))
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(broker, &v1.StatefulSet{}).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
					applied, ok := obj.(runtime.Unstructured)
					if !ok || applied.GetObjectKind().GroupVersionKind().Kind != statefulSetKind {
						return nil
					}
					content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(appliedWorkload)
					if err != nil {
						return err
					}
					applied.SetUnstructuredContent(content)
					return nil
				},
			}).Build()
			r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
			_, err := r.performReconciliation(t.Context(), logr.Discard(), broker.DeepCopy())
			g.Expect(err).NotTo(HaveOccurred())
			current := &v1alpha1.Broker{}
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(broker), current)).To(Succeed())
			condition := meta.FindStatusCondition(current.Status.Conditions, "Ready")
			g.Expect(condition).NotTo(BeNil())
			wantStatus, wantReason := metav1.ConditionFalse, "RolloutInProgress"
			if tc.wantReady {
				wantStatus, wantReason = metav1.ConditionTrue, "ReconciliationSuccessful"
			}
			g.Expect(condition.Status).To(Equal(wantStatus))
			g.Expect(condition.Reason).To(Equal(wantReason))
			g.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
			g.Expect(current.Status.Endpoint.Internal).NotTo(BeEmpty(), "available replicas should keep the endpoint published")
		})
	}
}

// Fixture names shared by the Broker/MeshSync reconcile tests, kept in one
// place so the repeated literals do not trip golangci-lint goconst.
const (
	testMesheryNamespace = "meshery"
	testAppName          = "meshery"
	testOtherNamespace   = "other-namespace"
	testOtherSecretName  = "other-secret"
	testOtherValue       = "other"
	testBrokerName       = "test-broker"
	testBrokerUID        = "broker-uid"
	testOverrideBroker   = "override-broker"
	testMeshSyncName     = "test-meshsync"
	testSyncName         = "test-sync"
	testNatsClusterIP    = "10.96.0.10"
	testNatsClientPort   = "client"
	testNatsURL          = "nats://10.96.0.10:4222"
	authTokenKey         = "token"
)

var _ = Describe("The test cases for customize resource: Broker's controller ", func() {

	var (
		namespace string
		ctx       context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("Testing Broker's nothing found logic", func() {
		It("Getting broker resource should be failing", func() {
			namespace = defaultNamespace
			broker := &v1alpha1.Broker{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, broker)
			Expect(err).To(HaveOccurred())
		})
	})

	It("Creating a broker resource", func() {
		namespace = defaultNamespace
		broker := &v1alpha1.Broker{
			TypeMeta: metav1.TypeMeta{
				APIVersion: testAPIVersion,
				Kind:       testBrokerKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultNamespace,
				Namespace: namespace,
			},
			Spec: v1alpha1.BrokerSpec{
				Size: 1,
			}}

		Expect(k8sClient.Create(ctx, broker)).Should(Succeed())
	})

	It("Getting broker resource should be successful", func() {
		namespace = defaultNamespace
		broker := &v1alpha1.Broker{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, broker)
		Expect(err).ToNot(HaveOccurred())
		Expect(broker.Spec.Size).To(Equal(int32(1)))
	})

	It("Updating broker resource should be successful", func() {
		namespace = defaultNamespace

		Eventually(func() error {
			broker := &v1alpha1.Broker{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, broker)
			if err != nil {
				return err
			}
			broker.Spec.Size = 2
			return k8sClient.Update(ctx, broker)
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

		By("Checking if the broker resource is updated")
		broker := &v1alpha1.Broker{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, broker)
		Expect(err).ToNot(HaveOccurred())
		Expect(broker.Spec.Size).To(Equal(int32(2)))
	})

	Context("Testing Broker's brokerpackage.CheckHealth function", func() {
		It("Checking broker health functions", func() {
			namespace = defaultNamespace
			broker := &v1alpha1.Broker{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, broker)
			Expect(err).ToNot(HaveOccurred())
			By("Ensuring no StatefulSet exists before health check")
			existingStatefulSet := &v1.StatefulSet{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: natsObjectName, Namespace: namespace}, existingStatefulSet)
			if err == nil {
				Expect(k8sClient.Delete(ctx, existingStatefulSet)).Should(Succeed())
				Eventually(func() bool {
					err = k8sClient.Get(ctx, types.NamespacedName{Name: natsObjectName, Namespace: namespace}, existingStatefulSet)
					return err != nil
				}).Should(BeTrue())
			}
			By("Checking if the broker is healthy, it should return an error")
			Expect(brokerpackage.CheckHealth(ctx, broker, k8sClient)).To(HaveOccurred())
			statefulSet := &v1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
					Name:      natsObjectName,
				},
				Spec: v1.StatefulSetSpec{
					Replicas: &broker.Spec.Size,
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							appLabelKey: brokerLabelValue,
						},
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Name: defaultNamespace,
							Labels: map[string]string{
								appLabelKey: brokerLabelValue,
							},
						},
						Spec: corev1.PodSpec{
							// A pod template must declare at least one container;
							// the apiserver rejects an empty container list with a
							// 422 (spec.template.spec.containers: Required value).
							Containers: []corev1.Container{
								{
									Name:  "nats",
									Image: "nats:latest",
								},
							},
						},
					},
				},
			}

			By("Creating statefulset resources for testing broker")
			// The BrokerReconciler runs against this same "default" Broker CR and
			// server-side-applies the meshery-nats StatefulSet on every reconcile,
			// so it can recreate the object in the window between the delete above
			// and this create. Adopt the existing StatefulSet on AlreadyExists
			// rather than racing the controller (previously a flaky 409 here).
			err = k8sClient.Create(ctx, statefulSet)
			if apierrors.IsAlreadyExists(err) {
				err = k8sClient.Get(ctx, types.NamespacedName{Name: natsObjectName, Namespace: namespace}, statefulSet)
			}
			Expect(err).ToNot(HaveOccurred())

			By("Health must still fail until ReadyReplicas reaches the desired count")
			Expect(brokerpackage.CheckHealth(ctx, broker, k8sClient)).To(HaveOccurred())

			By("Driving the StatefulSet to ready via the status subresource (no kubelet)")
			// Re-fetch before each attempt: a concurrent controller reconcile can
			// bump the StatefulSet's resourceVersion and make a one-shot status
			// update conflict.
			Eventually(func() error {
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: natsObjectName, Namespace: namespace}, statefulSet); err != nil {
					return err
				}
				statefulSet.Status.Replicas = broker.Spec.Size
				statefulSet.Status.ReadyReplicas = broker.Spec.Size
				return k8sClient.Status().Update(ctx, statefulSet)
			}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Checking if the broker is healthy, it should be successful")
			Expect(brokerpackage.CheckHealth(ctx, broker, k8sClient)).To(Succeed())
		})

	})

	Context("Testing Broker's Cleanup logic", func() {
		It("Deleting broker resource should be succeeding", func() {
			namespace = defaultNamespace
			broker := &v1alpha1.Broker{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: defaultNamespace, Namespace: namespace}, broker)
			Expect(err).ToNot(HaveOccurred())
			Expect(broker.GetFinalizers()).ShouldNot(ContainElement(brokerFinalizer))
			Expect(k8sClient.Delete(ctx, broker)).Should(Succeed())
		})
	})
})

type brokerCleanupFixture struct {
	broker  *v1alpha1.Broker
	objects []client.Object
}

func newBrokerCleanupFixture() *brokerCleanupFixture {
	one := int32(1)
	b := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{Name: "custom-broker", Namespace: "migration", UID: testBrokerUID}, Spec: v1alpha1.BrokerSpec{Size: one}}
	b.Status.Endpoint.Internal = "meshery-nats.migration.svc.cluster.local:4222"
	owner := *metav1.NewControllerRef(b, v1alpha1.GroupVersion.WithKind("Broker"))
	f := &brokerCleanupFixture{broker: b, objects: []client.Object{b}}
	for _, object := range brokerpackage.GetObjects(b) {
		o := object.(client.Object)
		o.SetUID(types.UID("current-" + o.GetName()))
		o.SetGeneration(1)
		o.SetOwnerReferences([]metav1.OwnerReference{owner})
		if sts, ok := o.(*v1.StatefulSet); ok {
			sts.Status = v1.StatefulSetStatus{ObservedGeneration: 1, Replicas: one, ReadyReplicas: one, UpdatedReplicas: one, CurrentRevision: "new", UpdateRevision: "new"}
		}
		f.objects = append(f.objects, o)
	}
	f.objects = append(f.objects,
		&v1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: b.Name, Namespace: b.Namespace, UID: "legacy-sts", Labels: legacyBrokerTestLabels(), OwnerReferences: []metav1.OwnerReference{owner}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: b.Name, Namespace: b.Namespace, UID: "legacy-service", Labels: legacyBrokerTestLabels(), OwnerReferences: []metav1.OwnerReference{owner}}},
		brokerpackage.BuildAuthSecret(b.Namespace, "test-token"),
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "keep-data", Namespace: b.Namespace, Labels: legacyBrokerTestLabels(), OwnerReferences: []metav1.OwnerReference{owner}}},
	)
	return f
}

func (f *brokerCleanupFixture) reconciler(t *testing.T) *BrokerReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := k8sscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.StatefulSet{}, &v1.Deployment{}, &v1alpha1.Broker{}).WithObjects(f.objects...).Build()
	return &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), Recorder: record.NewFakeRecorder(10)}
}

func (f *brokerCleanupFixture) addMeshSync() *v1.Deployment {
	m := &v1alpha1.MeshSync{ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: testOtherNamespace, UID: "meshsync-uid"}, Spec: v1alpha1.MeshSyncSpec{Size: 1, Broker: v1alpha1.MeshsyncBroker{Native: v1alpha1.NativeMeshsyncBroker{Name: f.broker.Name, Namespace: f.broker.Namespace}}}}
	m.Status.PublishingTo = natsURL(f.broker.Status.Endpoint.Internal)
	d := meshsyncpackage.GetServerObject(m, brokerpackage.AuthSecretName).(*v1.Deployment)
	d.Generation = 2
	d.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(m, v1alpha1.GroupVersion.WithKind(testMeshSyncKind))}
	d.Status = v1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	f.objects = append(f.objects, m, d)
	return d
}

func (f *brokerCleanupFixture) addMeshSyncSameNamespaceDefaulted() *v1.Deployment {
	m := &v1alpha1.MeshSync{ObjectMeta: metav1.ObjectMeta{Name: "consumer-same-ns", Namespace: f.broker.Namespace, UID: "meshsync-same-ns-uid"}, Spec: v1alpha1.MeshSyncSpec{Size: 1, Broker: v1alpha1.MeshsyncBroker{Native: v1alpha1.NativeMeshsyncBroker{Name: f.broker.Name}}}}
	m.Status.PublishingTo = natsURL(f.broker.Status.Endpoint.Internal)
	d := meshsyncpackage.GetServerObject(m, brokerpackage.AuthSecretName).(*v1.Deployment)
	d.Generation = 2
	d.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(m, v1alpha1.GroupVersion.WithKind(testMeshSyncKind))}
	d.Status = v1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	f.objects = append(f.objects, m, d)
	return d
}

func (f *brokerCleanupFixture) addMeshSyncNamespaceOnly() *v1.Deployment {
	m := &v1alpha1.MeshSync{ObjectMeta: metav1.ObjectMeta{Name: "consumer-ns-only", Namespace: f.broker.Namespace, UID: "meshsync-ns-only-uid"}, Spec: v1alpha1.MeshSyncSpec{Size: 1, Broker: v1alpha1.MeshsyncBroker{Native: v1alpha1.NativeMeshsyncBroker{Namespace: f.broker.Namespace}}}}
	m.Status.PublishingTo = natsURL(f.broker.Status.Endpoint.Internal)
	d := meshsyncpackage.GetServerObject(m, brokerpackage.AuthSecretName).(*v1.Deployment)
	d.Generation = 2
	d.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(m, v1alpha1.GroupVersion.WithKind(testMeshSyncKind))}
	d.Status = v1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	f.objects = append(f.objects, m, d)
	return d
}

func (f *brokerCleanupFixture) addMeshSyncCombinedNativeAndCustom() *v1.Deployment {
	m := &v1alpha1.MeshSync{
		ObjectMeta: metav1.ObjectMeta{Name: "consumer-combined", Namespace: testOtherNamespace, UID: "meshsync-combined-uid"},
		Spec: v1alpha1.MeshSyncSpec{
			Size: 1,
			Broker: v1alpha1.MeshsyncBroker{
				Native: v1alpha1.NativeMeshsyncBroker{Name: f.broker.Name, Namespace: f.broker.Namespace},
				Custom: v1alpha1.CustomMeshsyncBroker{URL: "nats://custom-broker.corp:4222"},
			},
		},
	}
	m.Status.PublishingTo = "nats://custom-broker.corp:4222"
	d := meshsyncpackage.GetServerObject(m, "").(*v1.Deployment)
	d.Generation = 2
	d.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(m, v1alpha1.GroupVersion.WithKind(testMeshSyncKind))}
	d.Status = v1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 0, ReadyReplicas: 0, AvailableReplicas: 0}
	f.objects = append(f.objects, m, d)
	return d
}

func TestIsLegacyBrokerChild(t *testing.T) {
	tests := []struct {
		modify func(*v1alpha1.Broker, client.Object)
		name   string
		want   bool
	}{
		{name: "custom Broker name", modify: func(_ *v1alpha1.Broker, _ client.Object) {}, want: true},
		{name: "hub owner version", modify: func(_ *v1alpha1.Broker, o client.Object) {
			o.GetOwnerReferences()[0].APIVersion = "meshery.io/v1alpha2"
		}, want: true},
		{name: "no owner", modify: func(_ *v1alpha1.Broker, o client.Object) { o.SetOwnerReferences(nil) }, want: false},
		{name: "different UID", modify: func(_ *v1alpha1.Broker, o client.Object) { o.GetOwnerReferences()[0].UID = testOtherValue }, want: false},
		{name: "noncontrolling reference", modify: func(_ *v1alpha1.Broker, o client.Object) {
			value := false
			o.GetOwnerReferences()[0].Controller = &value
		}, want: false},
		{name: "wrong owner group", modify: func(_ *v1alpha1.Broker, o client.Object) { o.GetOwnerReferences()[0].APIVersion = "other.io/v1alpha1" }, want: false},
		{name: "wrong owner kind", modify: func(_ *v1alpha1.Broker, o client.Object) { o.GetOwnerReferences()[0].Kind = testMeshSyncKind }, want: false},
		{name: "wrong owner name", modify: func(_ *v1alpha1.Broker, o client.Object) { o.GetOwnerReferences()[0].Name = testOtherValue }, want: false},
		{name: "missing legacy label", modify: func(_ *v1alpha1.Broker, o client.Object) { delete(o.GetLabels(), "component") }, want: false},
		{name: "unverified legacy name", modify: func(_ *v1alpha1.Broker, o client.Object) { o.SetName(testOtherValue) }, want: false},
		{name: "different namespace", modify: func(_ *v1alpha1.Broker, o client.Object) { o.SetNamespace(testOtherValue) }, want: false},
		{name: "current desired identity", modify: func(b *v1alpha1.Broker, o client.Object) {
			b.Name = natsObjectName
			o.SetName(b.Name)
			o.GetOwnerReferences()[0].Name = b.Name
		}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, kind := range []string{statefulSetKind, "Service"} {
				f := newBrokerCleanupFixture()
				var o client.Object
				for _, candidate := range f.objects {
					if candidate.GetName() == f.broker.Name && brokerChildKind(candidate) == kind {
						o = candidate
						break
					}
				}
				test.modify(f.broker, o)
				if got := isLegacyBrokerChild(f.broker, o); got != test.want {
					t.Fatalf("%T: match=%v, want %v", o, got, test.want)
				}
			}
		})
	}
}

func TestBrokerCleanupMigrationGate(t *testing.T) {
	tests := []struct {
		modify  func(*brokerCleanupFixture)
		name    string
		pending bool
	}{
		{name: "replacement ready", modify: func(_ *brokerCleanupFixture) {}, pending: false},
		{name: "missing endpoint", modify: func(f *brokerCleanupFixture) { f.broker.Status.Endpoint.Internal = "" }, pending: true},
		{name: "replacement unready", modify: func(f *brokerCleanupFixture) {
			f.replacementStatefulSet().Status.ReadyReplicas = 0
		}, pending: true},
		{name: "replacement revision outdated", modify: func(f *brokerCleanupFixture) {
			f.replacementStatefulSet().Status.CurrentRevision = "old"
		}, pending: true},
		{name: "replacement generation unobserved", modify: func(f *brokerCleanupFixture) {
			f.replacementStatefulSet().Status.ObservedGeneration = 0
		}, pending: true},
		{name: "cross namespace consumer ready", modify: func(f *brokerCleanupFixture) { f.addMeshSync() }, pending: false},
		{name: "combined native and custom consumer ignored", modify: func(f *brokerCleanupFixture) { f.addMeshSyncCombinedNativeAndCustom() }, pending: false},
		{name: "same namespace consumer defaulted ready", modify: func(f *brokerCleanupFixture) { f.addMeshSyncSameNamespaceDefaulted() }, pending: false},
		{name: "same namespace consumer defaulted pending rollout", modify: func(f *brokerCleanupFixture) { f.addMeshSyncSameNamespaceDefaulted().Status.UpdatedReplicas = 0 }, pending: true},
		{name: "namespace-only consumer pending rollout", modify: func(f *brokerCleanupFixture) { f.addMeshSyncNamespaceOnly().Status.UpdatedReplicas = 0 }, pending: true},
		{name: "consumer rollout pending", modify: func(f *brokerCleanupFixture) { f.addMeshSync().Status.UpdatedReplicas = 0 }, pending: true},
		{name: "consumer generation unobserved", modify: func(f *brokerCleanupFixture) { f.addMeshSync().Status.ObservedGeneration = 1 }, pending: true},
		{name: "consumer unavailable", modify: func(f *brokerCleanupFixture) { f.addMeshSync().Status.AvailableReplicas = 0 }, pending: true},
		{name: "consumer terminating old pods", modify: func(f *brokerCleanupFixture) { value := int32(1); f.addMeshSync().Status.TerminatingReplicas = &value }, pending: true},
		{name: "consumer still uses old endpoint", modify: func(f *brokerCleanupFixture) {
			d := f.addMeshSync()
			for i := range d.Spec.Template.Spec.Containers[0].Env {
				e := &d.Spec.Template.Spec.Containers[0].Env[i]
				if e.Name == testBrokerURLEnv {
					e.Value = testOldBrokerURL
				}
			}
		}, pending: true},
		{name: "consumer lacks token reference", modify: func(f *brokerCleanupFixture) {
			d := f.addMeshSync()
			for i := range d.Spec.Template.Spec.Containers[0].Env {
				e := &d.Spec.Template.Spec.Containers[0].Env[i]
				if e.Name == testNatsTokenEnv {
					e.ValueFrom = nil
					e.Value = "literal"
				}
			}
		}, pending: true},
		{name: "missing consumer deployment", modify: func(f *brokerCleanupFixture) { f.addMeshSync(); f.objects = f.objects[:len(f.objects)-1] }, pending: true},
		{name: "Broker deletion path", modify: func(f *brokerCleanupFixture) {
			now := metav1.Now()
			f.broker.DeletionTimestamp = &now
			f.broker.Finalizers = []string{brokerFinalizer}
		}, pending: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newBrokerCleanupFixture()
			test.modify(f)
			r := f.reconciler(t)
			retryAfter, err := r.cleanupObsoleteBrokerResources(context.Background(), f.broker)
			if err != nil {
				t.Fatal(err)
			}
			preserve := test.pending || f.broker.DeletionTimestamp != nil
			for _, o := range []client.Object{&v1.StatefulSet{}, &corev1.Service{}} {
				err := r.Get(context.Background(), types.NamespacedName{Name: f.broker.Name, Namespace: f.broker.Namespace}, o)
				if preserve && err != nil {
					t.Fatalf("legacy %T must survive: %v", o, err)
				}
				if !preserve && !apierrors.IsNotFound(err) {
					t.Fatalf("legacy %T must be removed: %v", o, err)
				}
			}
			if test.pending && retryAfter == 0 {
				t.Fatal("pending migration must request a retry")
			}
		})
	}
}

func TestBrokerCleanupPreservationAndIdempotency(t *testing.T) {
	f := newBrokerCleanupFixture()
	r := f.reconciler(t)
	ctx := context.Background()
	if _, err := r.cleanupObsoleteBrokerResources(ctx, f.broker); err != nil {
		t.Fatal(err)
	}
	for _, object := range f.objects {
		if isLegacyBrokerChild(f.broker, object) {
			continue
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			t.Fatalf("preserve %T %s: %v", object, object.GetName(), err)
		}
	}
	if retryAfter, err := r.cleanupObsoleteBrokerResources(ctx, f.broker); err != nil || retryAfter != 0 {
		t.Fatalf("repeat cleanup retry=%v, err=%v", retryAfter, err)
	}
	recorder := r.Recorder.(*record.FakeRecorder)
	if got := len(recorder.Events); got != 2 {
		t.Fatalf("cleanup events=%d, want exactly 2", got)
	}
}

func TestBrokerCleanupDeletePreconditions(t *testing.T) {
	f := newBrokerCleanupFixture()
	r := f.reconciler(t)
	ctx := context.Background()
	deletes := 0
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
		deletes++
		options := &client.DeleteOptions{}
		for _, opt := range opts {
			opt.ApplyToDelete(options)
		}
		if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != o.GetUID() || options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != o.GetResourceVersion() {
			t.Fatal("delete must guard both UID and resourceVersion")
		}
		return c.Delete(ctx, o, opts...)
	}})
	if _, err := r.cleanupObsoleteBrokerResources(ctx, f.broker); err != nil {
		t.Fatal(err)
	}
	if deletes != 2 {
		t.Fatalf("delete requests=%d, want 2", deletes)
	}
}

func TestBrokerCleanupDeleteFailures(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%v", conflict), func(t *testing.T) {
			f := newBrokerCleanupFixture()
			r := f.reconciler(t)
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, o client.Object, _ ...client.DeleteOption) error {
				resource := schema.GroupResource{Resource: "statefulsets"}
				cause := apierrors.NewForbidden(resource, o.GetName(), nil)
				if conflict {
					return apierrors.NewConflict(resource, o.GetName(), cause)
				}
				return cause
			}})
			retryAfter, err := r.cleanupObsoleteBrokerResources(context.Background(), f.broker)
			if retryAfter != 5*time.Second {
				t.Fatal("failed deletion needs a fast retry")
			}
			if conflict && err != nil {
				t.Fatalf("precondition conflict should revalidate: %v", err)
			}
			if !conflict && !apierrors.IsForbidden(err) {
				t.Fatalf("permission error must be surfaced: %v", err)
			}
			if len(r.Recorder.(*record.FakeRecorder).Events) != 0 {
				t.Fatal("failed deletion must not emit a success event")
			}
		})
	}
}

func (f *brokerCleanupFixture) replacementStatefulSet() *v1.StatefulSet {
	for _, object := range f.objects {
		if sts, ok := object.(*v1.StatefulSet); ok && sts.Name == natsObjectName {
			return sts
		}
	}
	panic("replacement StatefulSet missing from fixture")
}

func legacyBrokerTestLabels() map[string]string {
	return map[string]string{appLabelKey: testAppName, "component": brokerLabelValue}
}

// TestBrokerCleanupRetryIntervals distinguishes migration polling from deletion confirmation.
func TestBrokerCleanupRetryIntervals(t *testing.T) {
	markDeleting := func(f *brokerCleanupFixture, all bool) {
		for _, o := range f.objects {
			if isLegacyBrokerChild(f.broker, o) && (all || brokerChildKind(o) == statefulSetKind) {
				now := metav1.Now()
				o.SetDeletionTimestamp(&now)
				o.SetFinalizers([]string{"test.example/preserve-until-confirmed"})
			}
		}
	}
	tests := []struct {
		prepare    func(*brokerCleanupFixture)
		name       string
		want       time.Duration
		wantEvents int
	}{
		{name: "replacement not ready", prepare: func(f *brokerCleanupFixture) {
			f.replacementStatefulSet().Status.ReadyReplicas = 0
		}, want: time.Minute},
		{name: "consumer rollout blocked", prepare: func(f *brokerCleanupFixture) {
			f.addMeshSync().Status.UpdatedReplicas = 0
		}, want: time.Minute},
		{name: "deletion requested", prepare: func(_ *brokerCleanupFixture) {}, want: 5 * time.Second, wantEvents: 2},
		{name: "deletion already pending", prepare: func(f *brokerCleanupFixture) {
			markDeleting(f, true)
		}, want: 5 * time.Second},
		{name: "readiness drops after deletion started", prepare: func(f *brokerCleanupFixture) {
			markDeleting(f, true)
			f.replacementStatefulSet().Status.ReadyReplicas = 0
		}, want: 5 * time.Second},
		{name: "partial deletion with blocked migration", prepare: func(f *brokerCleanupFixture) {
			markDeleting(f, false)
			f.addMeshSync().Status.UpdatedReplicas = 0
		}, want: 5 * time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newBrokerCleanupFixture()
			test.prepare(f)
			r := f.reconciler(t)
			result, err := r.reconcileBrokerCleanup(context.Background(), f.broker)
			if err != nil || result.RequeueAfter != test.want {
				t.Fatalf("retry=%v, err=%v; want %v", result.RequeueAfter, err, test.want)
			}
			if got := len(r.Recorder.(*record.FakeRecorder).Events); got != test.wantEvents {
				t.Fatalf("events=%d, want %d", got, test.wantEvents)
			}
			if test.wantEvents == 0 {
				for _, o := range []client.Object{&v1.StatefulSet{}, &corev1.Service{}} {
					if getErr := r.Get(context.Background(), client.ObjectKeyFromObject(f.broker), o); getErr != nil {
						t.Fatalf("pending legacy %T must be retained: %v", o, getErr)
					}
				}
			}
			if test.wantEvents == 2 {
				result, err = r.reconcileBrokerCleanup(context.Background(), f.broker)
				if err != nil || result.RequeueAfter != 0 {
					t.Fatalf("completed cleanup retry=%v, err=%v", result.RequeueAfter, err)
				}
			}
		})
	}
}

// TestBrokerCleanupEquivalentSecretReference exercises an equivalent stored Secret selector.
func TestBrokerCleanupEquivalentSecretReference(t *testing.T) {
	f := newBrokerCleanupFixture()
	deployment := f.addMeshSync()
	for i := range deployment.Spec.Template.Spec.Containers[0].Env {
		e := &deployment.Spec.Template.Spec.Containers[0].Env[i]
		if e.Name == testNatsTokenEnv {
			required := false
			e.ValueFrom.SecretKeyRef.Optional = &required
		}
	}
	r := f.reconciler(t)
	if _, err := r.cleanupObsoleteBrokerResources(context.Background(), f.broker); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{&v1.StatefulSet{}, &corev1.Service{}} {
		err := r.Get(context.Background(), client.ObjectKeyFromObject(f.broker), o)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("equivalent required Secret reference must allow removal of legacy %T: %v", o, err)
		}
	}
}

// TestBrokerCleanupEnvironmentSemantics preserves endpoint and authentication requirements.
func TestBrokerCleanupEnvironmentSemantics(t *testing.T) {
	f := newBrokerCleanupFixture()
	want := f.addMeshSync().Spec.Template.Spec.Containers[0]
	tests := []struct {
		modify  func(*corev1.Container)
		name    string
		matches bool
	}{
		{name: "exact configuration", modify: func(_ *corev1.Container) {}, matches: true},
		{name: "explicitly required Secret", modify: func(c *corev1.Container) {
			value := false
			brokerCleanupTestEnv(c, testNatsTokenEnv).ValueFrom.SecretKeyRef.Optional = &value
		}, matches: true},
		{name: "optional Secret", modify: func(c *corev1.Container) {
			value := true
			brokerCleanupTestEnv(c, testNatsTokenEnv).ValueFrom.SecretKeyRef.Optional = &value
		}},
		{name: "wrong Secret name", modify: func(c *corev1.Container) {
			brokerCleanupTestEnv(c, testNatsTokenEnv).ValueFrom.SecretKeyRef.Name = testOtherSecretName
		}},
		{name: "wrong Secret key", modify: func(c *corev1.Container) {
			brokerCleanupTestEnv(c, testNatsTokenEnv).ValueFrom.SecretKeyRef.Key = "other-key"
		}},
		{name: "literal token", modify: func(c *corev1.Container) {
			e := brokerCleanupTestEnv(c, testNatsTokenEnv)
			e.ValueFrom, e.Value = nil, "literal-token"
		}},
		{name: "different token source", modify: func(c *corev1.Container) {
			brokerCleanupTestEnv(c, testNatsTokenEnv).ValueFrom = &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}
		}},
		{name: "old broker URL", modify: func(c *corev1.Container) {
			brokerCleanupTestEnv(c, testBrokerURLEnv).Value = testOldBrokerURL
		}},
		{name: "indirect broker URL", modify: func(c *corev1.Container) {
			e := brokerCleanupTestEnv(c, testBrokerURLEnv)
			e.Value = ""
			e.ValueFrom = &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "broker"}, Key: "url"}}
		}},
		{name: "missing token", modify: func(c *corev1.Container) {
			for i := range c.Env {
				if c.Env[i].Name == testNatsTokenEnv {
					c.Env = append(c.Env[:i], c.Env[i+1:]...)
					return
				}
			}
		}},
		{name: "missing URL", modify: func(c *corev1.Container) {
			for i := range c.Env {
				if c.Env[i].Name == testBrokerURLEnv {
					c.Env = append(c.Env[:i], c.Env[i+1:]...)
					return
				}
			}
		}},
		{name: "token defined after URL", modify: func(c *corev1.Container) {
			token, brokerURL := -1, -1
			for i := range c.Env {
				if c.Env[i].Name == testNatsTokenEnv {
					token = i
				}
				if c.Env[i].Name == testBrokerURLEnv {
					brokerURL = i
				}
			}
			c.Env[token], c.Env[brokerURL] = c.Env[brokerURL], c.Env[token]
		}},
		{name: "duplicate token", modify: func(c *corev1.Container) {
			duplicate := brokerCleanupTestEnv(c, testNatsTokenEnv).DeepCopy()
			duplicate.ValueFrom.SecretKeyRef.Name = testOtherSecretName
			c.Env = append(c.Env, *duplicate)
		}},
		{name: "duplicate URL", modify: func(c *corev1.Container) {
			c.Env = append(c.Env, corev1.EnvVar{Name: testBrokerURLEnv, Value: testOldBrokerURL})
		}},
		{name: "unrelated env addition", modify: func(c *corev1.Container) {
			c.Env = append(c.Env, corev1.EnvVar{Name: "EXTRA_ENV", Value: "unrelated"})
		}, matches: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			current := want.DeepCopy()
			test.modify(current)
			if got := brokerEnvMatches(want, []corev1.Container{*current}); got != test.matches {
				t.Fatalf("match=%v, want %v", got, test.matches)
			}
		})
	}
}

func brokerCleanupTestEnv(container *corev1.Container, name string) *corev1.EnvVar {
	for i := range container.Env {
		if container.Env[i].Name == name {
			return &container.Env[i]
		}
	}
	panic("broker environment fixture missing " + name)
}

// TestBrokerCleanupFailureRecovery verifies failure reporting and eventual condition recovery.
func TestBrokerCleanupFailureRecovery(t *testing.T) {
	ctx := context.Background()
	f := newBrokerCleanupFixture()
	r := f.reconciler(t)
	original := r.Client
	r.Client = interceptor.NewClient(original.(client.WithWatch), interceptor.Funcs{Delete: func(_ context.Context, _ client.WithWatch, o client.Object, _ ...client.DeleteOption) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "statefulsets"}, o.GetName(), nil)
	}})
	current := &v1alpha1.Broker{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(f.broker), current); err != nil {
		t.Fatal(err)
	}
	result, err := r.reconcileBrokerCleanup(ctx, current)
	if err == nil || result.RequeueAfter != 0 {
		t.Fatalf("API errors must be returned for controller backoff; retry=%v err=%v", result.RequeueAfter, err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(f.broker), current); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(current.Status.Conditions, "Cleanup")
	if condition == nil || condition.Status != metav1.ConditionFalse {
		t.Fatal("deletion failure must record a false Cleanup condition")
	}
	if len(r.Recorder.(*record.FakeRecorder).Events) != 0 {
		t.Fatal("failed deletion must not record success Events")
	}
	r.Client = original
	if _, err := r.reconcileBrokerCleanup(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(f.broker), current); err != nil {
		t.Fatal(err)
	}
	if result, err := r.reconcileBrokerCleanup(ctx, current); err != nil || result.RequeueAfter != 0 {
		t.Fatalf("successful cleanup must stop retrying: result=%v err=%v", result, err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(f.broker), current); err != nil {
		t.Fatal(err)
	}
	condition = meta.FindStatusCondition(current.Status.Conditions, "Cleanup")
	if condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatal("successful cleanup must clear the failure condition")
	}
}

// TestEnsureAuthSecret verifies the meshery-nats-auth Secret always holds a
// token. The NATS container reads it through a non-optional secretKeyRef, so a
// Secret without one leaves the pod in CreateContainerConfigError and the
// Broker never becomes Ready.
func TestEnsureAuthSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()

	tests := []struct {
		name      string
		existing  *corev1.Secret
		wantToken string // exact token; empty means any non-empty token
		wantOther string
	}{
		{name: "creates the Secret when it is missing"},
		{
			name: "keeps an existing token",
			existing: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace},
				Data:       map[string][]byte{authTokenKey: []byte("t-existing")},
			},
			wantToken: "t-existing",
		},
		{
			name: "adds a token when the key is missing",
			existing: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace},
				Data:       map[string][]byte{testOtherValue: []byte("x")},
			},
			wantOther: "x",
		},
		{
			name: "adds a token when the value is empty",
			existing: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace},
				Data:       map[string][]byte{authTokenKey: {}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
				Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
			}}
			objects := []client.Object{broker}
			if tc.existing != nil {
				objects = append(objects, tc.existing)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

			if err := r.ensureAuthSecret(ctx, broker); err != nil {
				t.Fatalf("ensureAuthSecret: %v", err)
			}

			secret := &corev1.Secret{}
			key := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}
			if err := c.Get(ctx, key, secret); err != nil {
				t.Fatalf("get %s: %v", brokerpackage.AuthSecretName, err)
			}
			// The fake client stores StringData as written, while the API server
			// converts it to Data, so accept either.
			token := string(secret.Data[authTokenKey])
			if token == "" {
				token = secret.StringData[authTokenKey]
			}
			if token == "" {
				t.Fatal("the auth Secret has no token; the NATS container cannot start")
			}
			if tc.wantToken != "" && token != tc.wantToken {
				t.Errorf("token = %q, want the existing %q", token, tc.wantToken)
			}
			if tc.wantOther != "" && string(secret.Data[testOtherValue]) != tc.wantOther {
				t.Errorf("other key = %q, want %q", secret.Data[testOtherValue], tc.wantOther)
			}
			if !metav1.IsControlledBy(secret, broker) {
				t.Errorf("expected %s to have controller OwnerReference pointing to Broker %s", brokerpackage.AuthSecretName, broker.Name)
			}
		})
	}
}

func TestEnsureAuthSecretOwnership(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()

	t.Run("AlreadyControlledByBrokerSkipsUpdate", func(t *testing.T) {
		broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
			Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
		}}
		existing := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: testMesheryNamespace,
			},
			Data: map[string][]byte{authTokenKey: []byte("t-preexisting")},
		}
		if err := ctrl.SetControllerReference(broker, existing, scheme); err != nil {
			t.Fatalf("SetControllerReference: %v", err)
		}
		updateCount := 0
		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, existing).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCount++
				return client.Update(ctx, obj, opts...)
			},
		})
		r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		if err := r.ensureAuthSecret(ctx, broker); err != nil {
			t.Fatalf("ensureAuthSecret: %v", err)
		}
		if updateCount != 0 {
			t.Errorf("expected 0 updates for Secret already controlled by Broker, got %d", updateCount)
		}
	})

	t.Run("PreExistingClusterRouteSecretGetsOwnerReference", func(t *testing.T) {
		broker := &v1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
			},
			Spec: v1alpha1.BrokerSpec{Size: 3},
		}
		clientSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace},
			Data:       map[string][]byte{authTokenKey: []byte(testClientToken)},
		}
		routeSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.RouteAuthSecretName, Namespace: testMesheryNamespace},
			Data:       map[string][]byte{authTokenKey: {}},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, clientSecret, routeSecret).Build()
		r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

		if err := r.ensureAuthSecret(ctx, broker); err != nil {
			t.Fatalf("ensureAuthSecret: %v", err)
		}

		for _, name := range []string{brokerpackage.AuthSecretName, brokerpackage.RouteAuthSecretName} {
			got := &corev1.Secret{}
			if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: testMesheryNamespace}, got); err != nil {
				t.Fatalf("get %s: %v", name, err)
			}
			if !metav1.IsControlledBy(got, broker) {
				t.Errorf("expected %s to have controller OwnerReference pointing to Broker %s", name, broker.Name)
			}
			if len(got.Data[authTokenKey]) == 0 {
				t.Errorf("expected %s to have a non-empty token", name)
			}
		}
	})
}

func TestEnsureAuthSecretExternalOwnership(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	isController := true
	const otherUID = types.UID("other-controller-uid")
	externalOwner := []metav1.OwnerReference{{
		APIVersion: testExternalSecretAPIVersion,
		Kind:       "ExternalSecret",
		Name:       testExternalSecretName,
		UID:        otherUID,
		Controller: &isController,
	}}

	tests := []struct {
		data        map[string][]byte
		name        string
		wantPending bool
		wantToken   string
		wantOther   string
	}{
		{
			name:      "valid external token is left untouched",
			data:      map[string][]byte{authTokenKey: []byte(testExternalToken)},
			wantToken: testExternalToken,
		},
		{
			name:        "empty external token is left for its owner",
			data:        map[string][]byte{authTokenKey: {}},
			wantPending: true,
		},
		{
			name:        "external secret without a token key is left for its owner",
			data:        map[string][]byte{testOtherValue: []byte("x")},
			wantPending: true,
			wantOther:   "x",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
				Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
			}}
			existing := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            brokerpackage.AuthSecretName,
					Namespace:       testMesheryNamespace,
					OwnerReferences: externalOwner,
				},
				Data: tc.data,
			}
			secretUpdates, brokerUpdates := 0, 0
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, existing).Build()
			c := interceptor.NewClient(base, interceptor.Funcs{
				Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					switch obj.(type) {
					case *corev1.Secret:
						secretUpdates++
					case *v1alpha1.Broker:
						brokerUpdates++
					}
					return client.Update(ctx, obj, opts...)
				},
			})
			r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

			err := r.ensureAuthSecret(ctx, broker)
			if tc.wantPending {
				if !errors.Is(err, errExternalAuthSecretPending) {
					t.Fatalf("ensureAuthSecret error = %v, want errExternalAuthSecretPending", err)
				}
			} else if err != nil {
				t.Fatalf("ensureAuthSecret: %v", err)
			}
			if secretUpdates != 0 {
				t.Errorf("external Secret was updated %d times, want 0", secretUpdates)
			}
			if brokerUpdates != 1 {
				t.Errorf("Broker annotation updates = %d, want 1", brokerUpdates)
			}

			secret := &corev1.Secret{}
			key := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}
			if err := c.Get(ctx, key, secret); err != nil {
				t.Fatalf("get %s: %v", brokerpackage.AuthSecretName, err)
			}
			if got := string(secret.Data[authTokenKey]); got != tc.wantToken {
				t.Errorf("token = %q, want %q", got, tc.wantToken)
			}
			if tc.wantOther != "" && string(secret.Data[testOtherValue]) != tc.wantOther {
				t.Errorf("other key = %q, want %q", secret.Data[testOtherValue], tc.wantOther)
			}
			if metav1.IsControlledBy(secret, broker) {
				t.Errorf("Secret must not be re-owned by Broker when controlled by another controller")
			}
			ctrlRef := metav1.GetControllerOf(secret)
			if ctrlRef == nil || ctrlRef.UID != otherUID {
				t.Errorf("controller OwnerReference = %+v, want UID %q", ctrlRef, otherUID)
			}

			updatedBroker := &v1alpha1.Broker{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(broker), updatedBroker); err != nil {
				t.Fatalf("get Broker: %v", err)
			}
			if got, want := updatedBroker.Annotations[brokerExternalAuthSecretsAnnotation], brokerpackage.AuthSecretName; got != want {
				t.Errorf("Broker annotation %s = %q, want %q", brokerExternalAuthSecretsAnnotation, got, want)
			}
		})
	}
}

func TestEnsureAuthSecretExternallyManagedLifecycle(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	isController := true
	const otherUID = types.UID("external-secret-controller")
	externalOwner := []metav1.OwnerReference{{
		APIVersion: testExternalSecretAPIVersion,
		Kind:       "ExternalSecret",
		Name:       testExternalSecretName,
		UID:        otherUID,
		Controller: &isController,
	}}

	broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
		Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
	}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            brokerpackage.AuthSecretName,
			Namespace:       testMesheryNamespace,
			OwnerReferences: externalOwner,
		},
		Data: map[string][]byte{authTokenKey: []byte(testExternalToken)},
	}
	secretWrites, brokerUpdates := 0, 0
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, secret).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			switch obj.(type) {
			case *corev1.Secret:
				secretWrites++
			case *v1alpha1.Broker:
				brokerUpdates++
			}
			return client.Update(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return client.Create(ctx, obj, opts...)
		},
	})
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
	key := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}

	// The first reconcile sees a Secret controlled by another controller and
	// records its name on the Broker.
	if err := r.ensureAuthSecret(ctx, broker); err != nil {
		t.Fatalf("first ensureAuthSecret: %v", err)
	}

	// While the Secret is missing, the operator must not create a token of its own.
	if err := base.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAuthSecret(ctx, broker); !errors.Is(err, errExternalAuthSecretPending) {
		t.Fatalf("ensureAuthSecret with missing external Secret = %v, want errExternalAuthSecretPending", err)
	}
	if err := base.Get(ctx, key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("missing external Secret was recreated: %v", err)
	}

	// Reconcile must not apply workloads that would change the running NATS
	// pod while its credential is absent.
	current := &v1alpha1.Broker{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(broker), current); err != nil {
		t.Fatal(err)
	}
	applied := 0
	patchClient := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == types.ApplyPatchType {
				applied++
			}
			return client.Patch(ctx, obj, patch, opts...)
		},
	})
	pr := &BrokerReconciler{Client: patchClient, Scheme: scheme, Log: logr.Discard()}
	if _, err := pr.reconcileBroker(ctx, current); !errors.Is(err, errExternalAuthSecretPending) {
		t.Fatalf("reconcileBroker with missing external Secret = %v, want errExternalAuthSecretPending", err)
	}
	if applied != 0 {
		t.Errorf("reconcileBroker applied %d objects while the external credential was missing, want 0", applied)
	}

	// Its owner restores the Secret; the Broker resumes and leaves it untouched.
	restored := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            brokerpackage.AuthSecretName,
			Namespace:       testMesheryNamespace,
			OwnerReferences: externalOwner,
		},
		Data: map[string][]byte{authTokenKey: []byte("t-restored")},
	}
	if err := base.Create(ctx, restored); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAuthSecret(ctx, current); err != nil {
		t.Fatalf("ensureAuthSecret after restore: %v", err)
	}
	if secretWrites != 0 {
		t.Errorf("operator wrote an externally managed Secret %d times, want 0", secretWrites)
	}
	if brokerUpdates != 1 {
		t.Errorf("Broker annotation updates = %d, want 1", brokerUpdates)
	}
}

func TestEnsureAuthSecretExternalAnnotationConflictPreservesOwnership(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	isController := true
	broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
		Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
	}}
	external := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerpackage.AuthSecretName,
			Namespace: testMesheryNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: testExternalSecretAPIVersion,
				Kind:       "ExternalSecret",
				Name:       testExternalSecretName,
				UID:        types.UID("external-secret-conflict-controller"),
				Controller: &isController,
			}},
		},
		Data: map[string][]byte{authTokenKey: []byte(testExternalToken)},
	}
	const concurrentAnnotation = "example.com/concurrent-writer"
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, external).Build()
	brokerUpdates, secretWrites := 0, 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			switch typed := obj.(type) {
			case *corev1.Secret:
				secretWrites++
			case *v1alpha1.Broker:
				brokerUpdates++
				if brokerUpdates == 1 {
					// Another writer updates the Broker before our first
					// annotation update lands, causing an optimistic conflict.
					stored := &v1alpha1.Broker{}
					if err := base.Get(ctx, client.ObjectKeyFromObject(typed), stored); err != nil {
						return err
					}
					if stored.Annotations == nil {
						stored.Annotations = map[string]string{}
					}
					stored.Annotations[concurrentAnnotation] = "kept"
					if err := base.Update(ctx, stored); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: "meshery.io", Resource: "brokers"},
						typed.Name,
						errors.New("simulated concurrent Broker update"),
					)
				}
			}
			return cl.Update(ctx, obj, opts...)
		},
	})
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	if err := r.ensureAuthSecret(ctx, broker); err != nil {
		t.Fatalf("ensureAuthSecret after annotation conflict: %v", err)
	}
	if brokerUpdates != 2 {
		t.Errorf("Broker updates = %d, want 2 (conflict then retry)", brokerUpdates)
	}
	if secretWrites != 0 {
		t.Errorf("external Secret was written %d times, want 0", secretWrites)
	}
	storedBroker := &v1alpha1.Broker{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(broker), storedBroker); err != nil {
		t.Fatal(err)
	}
	if got, want := storedBroker.Annotations[brokerExternalAuthSecretsAnnotation], brokerpackage.AuthSecretName; got != want {
		t.Errorf("Broker annotation %s = %q, want %q", brokerExternalAuthSecretsAnnotation, got, want)
	}
	if got := storedBroker.Annotations[concurrentAnnotation]; got != "kept" {
		t.Errorf("concurrent annotation was lost: got %q, want %q", got, "kept")
	}

	// Once recorded, deleting the external Secret before the next reconcile
	// must not make the operator generate its own replacement credential.
	if err := base.Delete(ctx, external); err != nil {
		t.Fatal(err)
	}
	current := &v1alpha1.Broker{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(broker), current); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAuthSecret(ctx, current); !errors.Is(err, errExternalAuthSecretPending) {
		t.Fatalf("ensureAuthSecret after external Secret deletion = %v, want errExternalAuthSecretPending", err)
	}
	if brokerUpdates != 2 {
		t.Errorf("Broker updates after deletion = %d, want 2", brokerUpdates)
	}
	if secretWrites != 0 {
		t.Errorf("external Secret was written %d times, want 0", secretWrites)
	}
	if err := base.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("operator recreated the deleted external Secret: %v", err)
	}
}

func TestEnsureAuthSecretBothExternalSecretsRecordedAcrossConflicts(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	isController := true
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
			Annotations: map[string]string{
				brokerExternalAuthSecretsAnnotation: "preexisting-external-auth",
			},
		},
		Spec: v1alpha1.BrokerSpec{Size: 3},
	}
	externalOwner := func(name string) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: testExternalSecretAPIVersion,
			Kind:       "ExternalSecret",
			Name:       name,
			UID:        types.UID("external-uid-" + name),
			Controller: &isController,
		}}
	}
	clientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            brokerpackage.AuthSecretName,
			Namespace:       testMesheryNamespace,
			OwnerReferences: externalOwner("external-client-auth"),
		},
		Data: map[string][]byte{authTokenKey: []byte(testClientToken)},
	}
	routeSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            brokerpackage.RouteAuthSecretName,
			Namespace:       testMesheryNamespace,
			OwnerReferences: externalOwner("external-route-auth"),
		},
		Data: map[string][]byte{authTokenKey: {}},
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, clientSecret, routeSecret).Build()
	brokerUpdates, secretWrites := 0, 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			switch typed := obj.(type) {
			case *corev1.Secret:
				secretWrites++
			case *v1alpha1.Broker:
				brokerUpdates++
				// Conflict on the first attempt for each Secret so the retry
				// must merge into the fresh Broker rather than overwrite it.
				if brokerUpdates == 1 || brokerUpdates == 3 {
					stored := &v1alpha1.Broker{}
					if err := base.Get(ctx, client.ObjectKeyFromObject(typed), stored); err != nil {
						return err
					}
					if stored.Annotations == nil {
						stored.Annotations = map[string]string{}
					}
					stored.Annotations[fmt.Sprintf("example.com/concurrent-%d", brokerUpdates)] = "kept"
					if err := base.Update(ctx, stored); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: "meshery.io", Resource: "brokers"},
						typed.Name,
						errors.New("simulated concurrent Broker update"),
					)
				}
			}
			return cl.Update(ctx, obj, opts...)
		},
	})
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	if err := r.ensureAuthSecret(ctx, broker); !errors.Is(err, errExternalAuthSecretPending) {
		t.Fatalf("ensureAuthSecret = %v, want errExternalAuthSecretPending for the empty route token", err)
	}
	if brokerUpdates != 4 {
		t.Errorf("Broker updates = %d, want 4 (two conflicts and two retries)", brokerUpdates)
	}
	if secretWrites != 0 {
		t.Errorf("external Secrets were written %d times, want 0", secretWrites)
	}
	storedBroker := &v1alpha1.Broker{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(broker), storedBroker); err != nil {
		t.Fatal(err)
	}
	wantAnnotation := strings.Join([]string{brokerpackage.AuthSecretName, brokerpackage.RouteAuthSecretName, "preexisting-external-auth"}, ",")
	if got := storedBroker.Annotations[brokerExternalAuthSecretsAnnotation]; got != wantAnnotation {
		t.Errorf("Broker annotation %s = %q, want %q", brokerExternalAuthSecretsAnnotation, got, wantAnnotation)
	}
	for _, key := range []string{"example.com/concurrent-1", "example.com/concurrent-3"} {
		if got := storedBroker.Annotations[key]; got != "kept" {
			t.Errorf("concurrent annotation %s = %q, want %q", key, got, "kept")
		}
	}
	if err := base.Delete(ctx, clientSecret); err != nil {
		t.Fatal(err)
	}
	if err := base.Delete(ctx, routeSecret); err != nil {
		t.Fatal(err)
	}
	current := &v1alpha1.Broker{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(broker), current); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAuthSecret(ctx, current); !errors.Is(err, errExternalAuthSecretPending) {
		t.Fatalf("ensureAuthSecret after deleting both external Secrets = %v, want errExternalAuthSecretPending", err)
	}
	for _, name := range []string{brokerpackage.AuthSecretName, brokerpackage.RouteAuthSecretName} {
		if err := base.Get(ctx, types.NamespacedName{Name: name, Namespace: testMesheryNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Errorf("operator recreated deleted external Secret %s: %v", name, err)
		}
	}
}

func TestEnsureAuthSecretConcurrentExternalCreate(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	isController := true
	const otherUID = types.UID("concurrent-external-controller")
	externalOwner := []metav1.OwnerReference{{
		APIVersion: testExternalSecretAPIVersion,
		Kind:       "ExternalSecret",
		Name:       testExternalSecretName,
		UID:        otherUID,
		Controller: &isController,
	}}

	tests := []struct {
		name        string
		token       []byte
		wantPending bool
	}{
		{name: "valid token is recorded and left untouched", token: []byte(testExternalToken)},
		{name: "empty token is recorded and waits for its owner", token: []byte{}, wantPending: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
				Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
			}}
			external := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            brokerpackage.AuthSecretName,
					Namespace:       testMesheryNamespace,
					OwnerReferences: externalOwner,
				},
				Data: map[string][]byte{authTokenKey: tc.token},
			}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, external).Build()
			getCalls, secretWrites := 0, 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						getCalls++
						if getCalls == 1 {
							// The first lookup misses the Secret that appears
							// before the Create below.
							return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
						}
					}
					return client.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						return apierrors.NewAlreadyExists(corev1.Resource("secrets"), obj.GetName())
					}
					return client.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						secretWrites++
					}
					return client.Update(ctx, obj, opts...)
				},
			})
			r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

			err := r.ensureAuthSecret(ctx, broker)
			if tc.wantPending {
				if !errors.Is(err, errExternalAuthSecretPending) {
					t.Fatalf("ensureAuthSecret error = %v, want errExternalAuthSecretPending", err)
				}
			} else if err != nil {
				t.Fatalf("ensureAuthSecret: %v", err)
			}
			if secretWrites != 0 {
				t.Errorf("external Secret was updated %d times, want 0", secretWrites)
			}
			stored := &corev1.Secret{}
			if err := base.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}, stored); err != nil {
				t.Fatal(err)
			}
			if got := string(stored.Data[authTokenKey]); got != string(tc.token) {
				t.Errorf("token = %q, want %q", got, tc.token)
			}
			if metav1.IsControlledBy(stored, broker) {
				t.Errorf("Secret must not be re-owned by Broker when controlled by another controller")
			}
			updatedBroker := &v1alpha1.Broker{}
			if err := base.Get(ctx, client.ObjectKeyFromObject(broker), updatedBroker); err != nil {
				t.Fatal(err)
			}
			if got, want := updatedBroker.Annotations[brokerExternalAuthSecretsAnnotation], brokerpackage.AuthSecretName; got != want {
				t.Errorf("Broker annotation %s = %q, want %q", brokerExternalAuthSecretsAnnotation, got, want)
			}
		})
	}
}

func TestEnsureAuthSecretExternallyManagedRouteSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	isController := true
	const otherUID = types.UID("external-route-controller")

	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID},
		Spec:       v1alpha1.BrokerSpec{Size: 3},
	}
	clientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace},
		Data:       map[string][]byte{authTokenKey: []byte(testClientToken)},
	}
	routeSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerpackage.RouteAuthSecretName,
			Namespace: testMesheryNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: testExternalSecretAPIVersion,
				Kind:       "ExternalSecret",
				Name:       "external-nats-route-auth",
				UID:        otherUID,
				Controller: &isController,
			}},
		},
		Data: map[string][]byte{authTokenKey: {}},
	}
	routeUpdates := 0
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, clientSecret, routeSecret).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if secret, ok := obj.(*corev1.Secret); ok && secret.Name == brokerpackage.RouteAuthSecretName {
				routeUpdates++
			}
			return client.Update(ctx, obj, opts...)
		},
	})
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	if err := r.ensureAuthSecret(ctx, broker); !errors.Is(err, errExternalAuthSecretPending) {
		t.Fatalf("ensureAuthSecret error = %v, want errExternalAuthSecretPending for the route Secret", err)
	}
	if routeUpdates != 0 {
		t.Errorf("external route Secret was updated %d times, want 0", routeUpdates)
	}
	storedRoute := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: brokerpackage.RouteAuthSecretName, Namespace: testMesheryNamespace}, storedRoute); err != nil {
		t.Fatal(err)
	}
	if len(storedRoute.Data[authTokenKey]) != 0 {
		t.Errorf("operator wrote a token into the external route Secret")
	}
	if metav1.IsControlledBy(storedRoute, broker) {
		t.Errorf("route Secret must not be re-owned by Broker")
	}
	updatedBroker := &v1alpha1.Broker{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(broker), updatedBroker); err != nil {
		t.Fatal(err)
	}
	if got, want := updatedBroker.Annotations[brokerExternalAuthSecretsAnnotation], brokerpackage.RouteAuthSecretName; got != want {
		t.Errorf("Broker annotation %s = %q, want %q", brokerExternalAuthSecretsAnnotation, got, want)
	}
}

func TestPerformReconciliationWaitsForExternallyManagedAuthSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testBrokerName,
			Namespace:   testMesheryNamespace,
			UID:         testBrokerUID,
			Annotations: map[string]string{brokerExternalAuthSecretsAnnotation: brokerpackage.AuthSecretName},
		},
		Spec: v1alpha1.BrokerSpec{Size: 1},
	}
	applied := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(broker).WithObjects(broker).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == types.ApplyPatchType {
				applied++
				return nil
			}
			return client.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	result, err := r.performReconciliation(ctx, logr.Discard(), broker.DeepCopy())
	if err != nil {
		t.Fatalf("performReconciliation: %v", err)
	}
	if result.RequeueAfter != externalAuthSecretRetryInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, externalAuthSecretRetryInterval)
	}
	if applied != 0 {
		t.Errorf("performReconciliation applied %d objects while the external credential was missing, want 0", applied)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("missing external Secret was recreated: %v", err)
	}
	stored := &v1alpha1.Broker{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(broker), stored); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(stored.Status.Conditions, "Ready")
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "WaitingForAuthSecret" {
		t.Errorf("Ready condition = %+v, want False/WaitingForAuthSecret", condition)
	}
}

func TestEnsureBrokerRouteSecret(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	ctx := context.Background()
	broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
		Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
	}}
	clientKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: broker.Namespace}
	routeKey := types.NamespacedName{Name: brokerpackage.RouteAuthSecretName, Namespace: broker.Namespace}
	const clientToken = testClientToken
	clientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: clientKey.Name, Namespace: clientKey.Namespace},
		Data:       map[string][]byte{authTokenKey: []byte(clientToken)},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, clientSecret).Build()
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}

	if err := r.ensureAuthSecret(ctx, broker); err != nil {
		t.Fatal(err)
	}
	routeSecret := &corev1.Secret{}
	if err := c.Get(ctx, routeKey, routeSecret); !apierrors.IsNotFound(err) {
		t.Fatalf("standalone broker must have no route Secret, got %v", err)
	}

	broker.Spec.Size = 3
	if err := r.ensureAuthSecret(ctx, broker); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, routeKey, routeSecret); err != nil {
		t.Fatal(err)
	}
	routeToken := routeSecret.StringData[authTokenKey]
	if routeToken == "" || routeToken == clientToken || !metav1.IsControlledBy(routeSecret, broker) {
		t.Fatal("the broker must own a non-empty route credential separate from its client token")
	}

	// Simulate the API server storing StringData as Data.
	routeSecret.Data = map[string][]byte{authTokenKey: []byte(routeToken)}
	routeSecret.StringData = nil
	if err := c.Update(ctx, routeSecret); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAuthSecret(ctx, broker); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, routeKey, routeSecret); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, clientKey, clientSecret); err != nil {
		t.Fatal(err)
	}
	if string(routeSecret.Data[authTokenKey]) != routeToken || string(clientSecret.Data[authTokenKey]) != clientToken {
		t.Fatal("reconciling the broker must preserve both credentials")
	}
}

func TestAPIServerHost(t *testing.T) {
	tests := []struct {
		name string
		cfg  *rest.Config
		want string
	}{
		{
			name: "nil config returns empty string",
			cfg:  nil,
			want: "",
		},
		{
			name: "empty host returns empty string",
			cfg:  &rest.Config{},
			want: "",
		},
		{
			name: "configured host is preserved",
			cfg:  &rest.Config{Host: "https://apiserver.example.com:6443"},
			want: "https://apiserver.example.com:6443",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := apiServerHost(tc.cfg); got != tc.want {
				t.Errorf("apiServerHost() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetBrokerEndpointNilKubeConfig(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)
	wantInternal := testNatsClusterIP + ":4222"

	tests := []struct {
		svcSpec      corev1.ServiceSpec
		kubeConfig   *rest.Config
		name         string
		wantExternal string
		svcStatus    corev1.ServiceStatus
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
			name: "NodePort with configured KubeConfig",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeNodePort,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222, NodePort: 30422}},
			},
			kubeConfig:   &rest.Config{Host: "https://nodeport-api.example.com:6443"},
			wantExternal: "nodeport-api.example.com:30422",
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
					Ingress: []corev1.LoadBalancerIngress{{IP: "203.0.113.10"}},
				},
			},
			wantExternal: "203.0.113.10:4222",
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

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, service).Build()
			r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: tc.kubeConfig}

			if err := r.getBrokerEndpoint(context.Background(), logr.Discard(), broker); err != nil {
				t.Fatalf("getBrokerEndpoint failed: %v", err)
			}
			if broker.Status.Endpoint.Internal != wantInternal {
				t.Errorf("Endpoint.Internal = %q, want %q", broker.Status.Endpoint.Internal, wantInternal)
			}
			if broker.Status.Endpoint.External != tc.wantExternal {
				t.Errorf("Endpoint.External = %q, want %q", broker.Status.Endpoint.External, tc.wantExternal)
			}
		})
	}
}

func TestReconcileBrokerConnections(t *testing.T) {
	scheme := setupMeshSyncTestScheme(t)

	tests := []struct {
		initial     *v1alpha1.BrokerConnectionSummary
		querier     brokerpackage.ConnzQuerier
		name        string
		want        v1alpha1.BrokerConnectionSummary
		wantPatches int
		size        int32
	}{
		{
			name: "updates status on first poll",
			size: 3,
			querier: func(_ context.Context, _ string) (int32, error) {
				return 2, nil
			},
			want: v1alpha1.BrokerConnectionSummary{
				TotalClients:      6,
				ReachableReplicas: 3,
				DesiredReplicas:   3,
				Partial:           false,
			},
			wantPatches: 1,
		},
		{
			name: "skips status patch when summary is unchanged",
			size: 2,
			initial: &v1alpha1.BrokerConnectionSummary{
				TotalClients:      4,
				ReachableReplicas: 2,
				DesiredReplicas:   2,
				Partial:           false,
			},
			querier: func(_ context.Context, _ string) (int32, error) {
				return 2, nil
			},
			want: v1alpha1.BrokerConnectionSummary{
				TotalClients:      4,
				ReachableReplicas: 2,
				DesiredReplicas:   2,
				Partial:           false,
			},
			wantPatches: 0,
		},
		{
			name: "records partial true when all replicas are unreachable",
			size: 2,
			querier: func(_ context.Context, _ string) (int32, error) {
				return 0, brokerpackage.ErrBrokerConnzQuery("dial tcp timeout")
			},
			want: v1alpha1.BrokerConnectionSummary{
				TotalClients:      0,
				ReachableReplicas: 0,
				DesiredReplicas:   2,
				Partial:           true,
			},
			wantPatches: 1,
		},
		{
			name: "clears partial true on recovery in stored status",
			size: 2,
			initial: &v1alpha1.BrokerConnectionSummary{
				TotalClients:      1,
				ReachableReplicas: 1,
				DesiredReplicas:   2,
				Partial:           true,
			},
			querier: func(_ context.Context, _ string) (int32, error) {
				return 3, nil
			},
			want: v1alpha1.BrokerConnectionSummary{
				TotalClients:      6,
				ReachableReplicas: 2,
				DesiredReplicas:   2,
				Partial:           false,
			},
			wantPatches: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broker := &v1alpha1.Broker{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testBrokerName,
					Namespace: testMesheryNamespace,
				},
				Spec: v1alpha1.BrokerSpec{Size: tc.size},
				Status: v1alpha1.BrokerStatus{
					Connections: tc.initial,
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled"},
					},
				},
			}

			patchCalls := 0
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(broker).
				WithStatusSubresource(broker).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patchCalls++
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			r := &BrokerReconciler{
				Client:       c,
				Scheme:       scheme,
				Log:          logr.Discard(),
				ConnzQuerier: tc.querier,
			}

			r.reconcileBrokerConnections(context.Background(), logr.Discard(), broker)

			if patchCalls != tc.wantPatches {
				t.Errorf("status patch calls = %d, want %d", patchCalls, tc.wantPatches)
			}
			if !brokerpackage.ConnectionSummariesEqual(broker.Status.Connections, &tc.want) {
				t.Errorf("Connections = %+v, want %+v", broker.Status.Connections, &tc.want)
			}
			stored := &v1alpha1.Broker{}
			if err := c.Get(context.Background(), types.NamespacedName{Name: testBrokerName, Namespace: testMesheryNamespace}, stored); err != nil {
				t.Fatalf("failed to re-fetch broker: %v", err)
			}
			if !brokerpackage.ConnectionSummariesEqual(stored.Status.Connections, &tc.want) {
				t.Errorf("stored Connections = %+v, want %+v", stored.Status.Connections, &tc.want)
			}
			readyCond := meta.FindStatusCondition(broker.Status.Conditions, "Ready")
			if readyCond == nil || readyCond.Status != metav1.ConditionTrue {
				t.Errorf("Ready condition was unexpectedly altered: %+v", readyCond)
			}
		})
	}
}
