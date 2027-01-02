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
	testBrokerRevision   = "rev1"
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
			Data:       map[string][]byte{authTokenKey: []byte("t-client")},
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

	tests := []struct {
		data        map[string][]byte
		name        string
		wantUpdates int
	}{
		{
			name:        "valid token skips update and retains external controller",
			data:        map[string][]byte{authTokenKey: []byte("t-external")},
			wantUpdates: 0,
		},
		{
			name:        "empty token repairs credential without re-owning",
			data:        map[string][]byte{authTokenKey: {}},
			wantUpdates: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broker := &v1alpha1.Broker{ObjectMeta: metav1.ObjectMeta{
				Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID,
			}}
			existing := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      brokerpackage.AuthSecretName,
					Namespace: testMesheryNamespace,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "external-secrets.io/v1beta1",
						Kind:       "ExternalSecret",
						Name:       "external-nats-auth",
						UID:        otherUID,
						Controller: &isController,
					}},
				},
				Data: tc.data,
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
			if updateCount != tc.wantUpdates {
				t.Errorf("updateCount = %d, want %d", updateCount, tc.wantUpdates)
			}

			secret := &corev1.Secret{}
			key := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: testMesheryNamespace}
			if err := c.Get(ctx, key, secret); err != nil {
				t.Fatalf("get %s: %v", brokerpackage.AuthSecretName, err)
			}
			if len(secret.Data[authTokenKey]) == 0 {
				t.Errorf("expected non-empty token on Secret")
			}
			if metav1.IsControlledBy(secret, broker) {
				t.Errorf("Secret must not be re-owned by Broker when already controlled by another controller")
			}
			ctrlRef := metav1.GetControllerOf(secret)
			if ctrlRef == nil || ctrlRef.UID != otherUID {
				t.Errorf("controller OwnerReference = %+v, want UID %q", ctrlRef, otherUID)
			}
		})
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
	const clientToken = "t-client"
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

func TestGetBrokerEndpoint(t *testing.T) {
	const testHostIP = "172.18.0.2"
	scheme := setupMeshSyncTestScheme(t)
	wantInternal := testNatsClusterIP + ":4222"

	tests := []struct {
		svcSpec      corev1.ServiceSpec
		kubeConfig   *rest.Config
		name         string
		hostIP       string
		override     string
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
			name: "NodePort prefers the host IP over the API server",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeNodePort,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222, NodePort: 30422}},
			},
			kubeConfig:   &rest.Config{Host: "https://10.96.0.1:443"},
			hostIP:       testHostIP,
			wantExternal: testHostIP + ":30422",
		},
		{
			name: "NodePort with an IPv6 host IP",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeNodePort,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222, NodePort: 30422}},
			},
			hostIP:       "fd00::2",
			wantExternal: "[fd00::2]:30422",
		},
		{
			name: "NodePort override wins over the host IP",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeNodePort,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222, NodePort: 30422}},
			},
			hostIP:       testHostIP,
			override:     "nats.example.com:4222",
			wantExternal: "nats.example.com:4222",
		},
		{
			name: "ClusterIP ignores the host IP",
			svcSpec: corev1.ServiceSpec{
				Type:      corev1.ServiceTypeClusterIP,
				ClusterIP: testNatsClusterIP,
				Ports:     []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}},
			},
			hostIP: testHostIP,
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
			broker.Spec.Service.ExternalEndpointOverride = tc.override
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      natsObjectName,
					Namespace: testMesheryNamespace,
				},
				Spec:   tc.svcSpec,
				Status: tc.svcStatus,
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(broker, service).Build()
			r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard(), KubeConfig: tc.kubeConfig, HostIP: tc.hostIP}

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

func testApplyReadyBroker(obj runtime.ApplyConfiguration) error {
	applied, ok := obj.(runtime.Unstructured)
	if !ok {
		return nil
	}
	switch applied.GetObjectKind().GroupVersionKind().Kind {
	case statefulSetKind:
		sts := &v1.StatefulSet{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(applied.UnstructuredContent(), sts); err != nil {
			return err
		}
		sts.Generation = 1
		sts.Status = v1.StatefulSetStatus{
			ObservedGeneration: 1,
			Replicas:           1,
			ReadyReplicas:      1,
			UpdatedReplicas:    1,
			CurrentRevision:    testBrokerRevision,
			UpdateRevision:     testBrokerRevision,
		}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sts)
		if err != nil {
			return err
		}
		applied.SetUnstructuredContent(content)
	case "Service":
		svc := &corev1.Service{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(applied.UnstructuredContent(), svc); err != nil {
			return err
		}
		if svc.Name == natsObjectName {
			svc.Spec.ClusterIP = testNatsClusterIP
		}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(svc)
		if err != nil {
			return err
		}
		applied.SetUnstructuredContent(content)
	}
	return nil
}

func testBrokerObjects(broker *v1alpha1.Broker) []client.Object {
	objects := []client.Object{
		broker,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: brokerpackage.AuthSecretName, Namespace: broker.Namespace},
			Data:       map[string][]byte{authTokenKey: []byte("test-token")},
		},
	}
	for _, obj := range brokerpackage.GetObjects(broker) {
		switch o := obj.(type) {
		case *v1.StatefulSet:
			o.Generation = 1
			o.Status = v1.StatefulSetStatus{
				ObservedGeneration: 1,
				Replicas:           1,
				ReadyReplicas:      1,
				UpdatedReplicas:    1,
				CurrentRevision:    testBrokerRevision,
				UpdateRevision:     testBrokerRevision,
			}
		case *corev1.Service:
			if o.Name == natsObjectName {
				o.Spec.ClusterIP = testNatsClusterIP
			}
		}
		objects = append(objects, obj.(client.Object))
	}
	return objects
}

func testBrokerSingleStatusWrite(t *testing.T, scheme *runtime.Scheme) {
	t.Helper()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID, Generation: 1},
		Spec:       v1alpha1.BrokerSpec{Size: 1},
		Status: v1alpha1.BrokerStatus{
			Endpoint: v1alpha1.Endpoint{Internal: "10.96.0.10:4222", External: "203.0.113.10:4222"},
			Connections: &v1alpha1.BrokerConnectionSummary{
				TotalClients:      1,
				ReachableReplicas: 1,
				DesiredReplicas:   1,
				Partial:           false,
			},
		},
	}
	objects := testBrokerObjects(broker)
	updateCalls, patchCalls := 0, 0
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(broker, &v1.StatefulSet{}).WithObjects(objects...).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
			return testApplyReadyBroker(obj)
		},
		SubResourceUpdate: func(ctx context.Context, cli client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			updateCalls++
			return cli.Status().Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, cli client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patchCalls++
			return cli.Status().Patch(ctx, obj, patch, opts...)
		},
	})
	r := &BrokerReconciler{
		Client:       c,
		Scheme:       scheme,
		Log:          logr.Discard(),
		ConnzQuerier: func(_ context.Context, _ string) (int32, error) { return 1, nil },
	}
	res, err := r.performReconciliation(context.Background(), logr.Discard(), broker.DeepCopy())
	if err != nil || res.RequeueAfter != connzPollInterval {
		t.Fatalf("performReconciliation = (%+v, %v), want RequeueAfter=%v and nil err", res, err, connzPollInterval)
	}
	if updateCalls != 1 || patchCalls != 0 {
		t.Fatalf("status update=%d patch=%d, want 1 Update and 0 Patch", updateCalls, patchCalls)
	}
	stored := &v1alpha1.Broker{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(broker), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Endpoint.External != "" {
		t.Errorf("external endpoint = %q, want empty after revert to ClusterIP", stored.Status.Endpoint.External)
	}
	if !meta.IsStatusConditionTrue(stored.Status.Conditions, "Ready") {
		t.Errorf("Ready condition = %+v, want True", stored.Status.Conditions)
	}
}

func testBrokerReconcileStatusConflict(t *testing.T, scheme *runtime.Scheme) {
	t.Helper()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID, Generation: 1},
		Spec:       v1alpha1.BrokerSpec{Size: 1},
	}
	objects := testBrokerObjects(broker)
	patchCalls, listCalls := 0, 0
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(broker, &v1.StatefulSet{}).WithObjects(objects...).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
			return testApplyReadyBroker(obj)
		},
		List: func(ctx context.Context, cli client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			listCalls++
			return cli.List(ctx, list, opts...)
		},
		SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "brokers"}, obj.GetName(), nil)
		},
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			patchCalls++
			return nil
		},
	})
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
	res, err := r.performReconciliation(context.Background(), logr.Discard(), broker.DeepCopy())
	if err != nil || res.RequeueAfter != healthCheckRetryInterval {
		t.Fatalf("performReconciliation = (%+v, %v), want RequeueAfter=%v and nil err", res, err, healthCheckRetryInterval)
	}
	if patchCalls != 0 {
		t.Errorf("patchCalls = %d, want 0 after status update conflict", patchCalls)
	}
	if listCalls != 0 {
		t.Errorf("listCalls = %d, want 0 so cleanup does not run after status update conflict", listCalls)
	}
}

func testBrokerCleanupStatusConflict(t *testing.T, scheme *runtime.Scheme) {
	t.Helper()
	broker := &v1alpha1.Broker{
		ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: testMesheryNamespace, UID: testBrokerUID},
		Status: v1alpha1.BrokerStatus{
			Conditions: []metav1.Condition{{
				Type:               "Cleanup",
				Status:             metav1.ConditionFalse,
				Reason:             "CleanupFailed",
				Message:            "previous failure",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(broker).WithObjects(broker).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "brokers"}, obj.GetName(), nil)
		},
	})
	r := &BrokerReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
	res, err := r.reconcileBrokerCleanup(context.Background(), broker.DeepCopy())
	if err != nil || res.RequeueAfter != healthCheckRetryInterval {
		t.Fatalf("reconcileBrokerCleanup = (%+v, %v), want RequeueAfter=%v and nil err", res, err, healthCheckRetryInterval)
	}
}

func TestBrokerSingleStatusWriteAndConflictHandling(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := k8sscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("performs one status write and clears stale external endpoint", func(t *testing.T) {
		testBrokerSingleStatusWrite(t, scheme)
	})
	t.Run("requeues on 409 conflict during performReconciliation without patching", func(t *testing.T) {
		testBrokerReconcileStatusConflict(t, scheme)
	})
	t.Run("requeues on 409 conflict when clearing Cleanup condition", func(t *testing.T) {
		testBrokerCleanupStatusConflict(t, scheme)
	})
}
