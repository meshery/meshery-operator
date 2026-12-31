package controllers

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	brokerpackage "github.com/meshery/meshery-operator/pkg/broker"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	errWantInvalidAdmission   = "want an Invalid admission error, got %v"
	unstructuredAPIVersionKey = "apiVersion"
	unstructuredKindKey       = "kind"
	unstructuredMetadataKey   = "metadata"
	unstructuredSpecKey       = "spec"
	unstructuredNameKey       = "name"
	unstructuredNamespaceKey  = "namespace"
	mesheryAPIGroupPrefix     = "meshery.io/"
)

var servedAdmissionVersions = []string{"v1alpha1", "v1alpha2"}

var _ = Describe("Controller update reconciliation", func() {
	ctx := context.Background()

	createNamespace := func(name string) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		err := k8sClient.Create(ctx, ns)
		if err != nil {
			Expect(err.Error()).To(ContainSubstring("already exists"))
		}
	}

	DescribeTable("refreshes a namespace-only MeshSync when the NATS Service port changes",
		func(brokerNamespacePrefix, meshsyncNamespacePrefix string) {
			brokerNamespace := fmt.Sprintf("%s-%d", brokerNamespacePrefix, GinkgoRandomSeed())
			meshsyncNamespace := fmt.Sprintf("%s-%d", meshsyncNamespacePrefix, GinkgoRandomSeed())
			createNamespace(brokerNamespace)
			if meshsyncNamespace != brokerNamespace {
				createNamespace(meshsyncNamespace)
			}

			const initialPort = 4222
			const updatedPort = 14222
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: natsObjectName, Namespace: brokerNamespace},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{Name: testNatsClientPort, Port: initialPort}},
				},
			}
			Expect(k8sClient.Create(ctx, service)).To(Succeed())

			// No Broker CR exists. MeshSync gets its endpoint directly from the Service.
			key := types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNamespace}
			meshsync := &mesheryv1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: mesheryv1alpha1.MeshSyncSpec{
					Size: 1,
					Broker: mesheryv1alpha1.MeshsyncBroker{
						Native: mesheryv1alpha1.NativeMeshsyncBroker{Namespace: brokerNamespace},
					},
				},
			}
			Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

			By("simulating a ready MeshSync Deployment in envtest")
			Eventually(func() error {
				deployment := &appsv1.Deployment{}
				if err := k8sClient.Get(ctx, key, deployment); err != nil {
					return err
				}
				deployment.Status.ObservedGeneration = deployment.Generation
				deployment.Status.Replicas = 1
				deployment.Status.ReadyReplicas = 1
				return k8sClient.Status().Update(ctx, deployment)
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			expectEndpoint := func(port int) {
				wantURL := natsURL(net.JoinHostPort(service.Spec.ClusterIP, strconv.Itoa(port)))
				Eventually(func(g Gomega) {
					deployment := &appsv1.Deployment{}
					g.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
					g.Expect(deployment.Spec.Template.Spec.Containers).ToNot(BeEmpty())
					g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElement(
						corev1.EnvVar{Name: testBrokerURLEnv, Value: wantURL},
					))

					current := &mesheryv1alpha1.MeshSync{}
					g.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
					g.Expect(current.Status.PublishingTo).To(Equal(wantURL))
					g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, meshsyncReadyCondition)).To(BeTrue())
				}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
			}
			expectEndpoint(initialPort)

			By("changing only the NATS Service client port")
			service.Spec.Ports[0].Port = updatedPort
			Expect(k8sClient.Update(ctx, service)).To(Succeed())
			expectEndpoint(updatedPort)
		},
		Entry("in the same namespace", "broker-service-local", "broker-service-local"),
		Entry("across namespaces", "broker-service-remote", "meshsync-service-remote"),
	)

	It("updates an existing broker statefulset when the broker spec changes", func() {
		namespace := fmt.Sprintf("broker-update-%d", GinkgoRandomSeed())
		name := "broker-update"
		createNamespace(namespace)

		broker := &mesheryv1alpha1.Broker{
			TypeMeta: metav1.TypeMeta{
				APIVersion: testAPIVersion,
				Kind:       testBrokerKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: mesheryv1alpha1.BrokerSpec{
				Size: 1,
			},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		// Broker-owned objects use the fixed chart release name, not the CR name.
		statefulSetKey := types.NamespacedName{Name: natsObjectName, Namespace: namespace}
		Eventually(func(g Gomega) {
			statefulSet := &appsv1.StatefulSet{}
			g.Expect(k8sClient.Get(ctx, statefulSetKey, statefulSet)).To(Succeed())
			g.Expect(statefulSet.Spec.Replicas).ToNot(BeNil())
			g.Expect(*statefulSet.Spec.Replicas).To(Equal(int32(1)))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func() error {
			current := &mesheryv1alpha1.Broker{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, current); err != nil {
				return err
			}
			current.Spec.Size = 2
			return k8sClient.Update(ctx, current)
		}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			statefulSet := &appsv1.StatefulSet{}
			g.Expect(k8sClient.Get(ctx, statefulSetKey, statefulSet)).To(Succeed())
			g.Expect(statefulSet.Spec.Replicas).ToNot(BeNil())
			g.Expect(*statefulSet.Spec.Replicas).To(Equal(int32(2)))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("updates an existing meshsync deployment when the meshsync spec changes", func() {
		namespace := fmt.Sprintf("meshsync-update-%d", GinkgoRandomSeed())
		name := "meshsync-update"
		createNamespace(namespace)

		meshsync := &mesheryv1alpha1.MeshSync{
			TypeMeta: metav1.TypeMeta{
				APIVersion: testAPIVersion,
				Kind:       testMeshSyncKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Custom: mesheryv1alpha1.CustomMeshsyncBroker{
						URL: "nats://broker-old:4222",
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

		deploymentKey := types.NamespacedName{Name: name, Namespace: namespace}
		Eventually(func(g Gomega) {
			deployment := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			g.Expect(deployment.Spec.Replicas).ToNot(BeNil())
			g.Expect(*deployment.Spec.Replicas).To(Equal(int32(1)))
			g.Expect(deployment.Spec.Template.Spec.Containers).ToNot(BeEmpty())
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).ToNot(BeEmpty())
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Env[0].Value).To(Equal("nats://broker-old:4222"))
			g.Expect(deployment.Spec.Template.Spec.ServiceAccountName).To(Equal(testMeshSyncServiceAccount),
				"MeshSync pods must run under the ServiceAccount the operator was configured with")
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func() error {
			current := &mesheryv1alpha1.MeshSync{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, current); err != nil {
				return err
			}
			current.Spec.Size = 2
			current.Spec.Broker.Custom.URL = "nats://broker-new:4222"
			return k8sClient.Update(ctx, current)
		}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			deployment := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			g.Expect(deployment.Spec.Replicas).ToNot(BeNil())
			g.Expect(*deployment.Spec.Replicas).To(Equal(int32(2)))
			g.Expect(deployment.Spec.Template.Spec.Containers).ToNot(BeEmpty())
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).ToNot(BeEmpty())
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Env[0].Value).To(Equal("nats://broker-new:4222"))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("reconciles the broker Service type in place when spec.service.type changes", func() {
		namespace := fmt.Sprintf("broker-net-%d", GinkgoRandomSeed())
		name := "broker-net"
		createNamespace(namespace)

		broker := &mesheryv1alpha1.Broker{
			TypeMeta:   metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testBrokerKind},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: mesheryv1alpha1.BrokerSpec{
				Size:    1,
				Service: mesheryv1alpha1.BrokerServiceSpec{Type: corev1.ServiceTypeClusterIP},
			},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		svcKey := types.NamespacedName{Name: natsObjectName, Namespace: namespace}
		By("the NATS Service is created as ClusterIP")
		Eventually(func(g Gomega) {
			svc := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("patching the Broker to NodePort reconciles the live Service in place (no recreation)")
		Eventually(func() error {
			current := &mesheryv1alpha1.Broker{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, current); err != nil {
				return err
			}
			current.Spec.Service.Type = corev1.ServiceTypeNodePort
			return k8sClient.Update(ctx, current)
		}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			svc := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("clearing spec.service.type reverts the live Service back to ClusterIP")
		Eventually(func() error {
			current := &mesheryv1alpha1.Broker{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, current); err != nil {
				return err
			}
			current.Spec.Service.Type = ""
			return k8sClient.Update(ctx, current)
		}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			svc := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("rejects loadBalancerClass on a non-LoadBalancer service via CEL", func() {
		namespace := fmt.Sprintf("broker-cel-%d", GinkgoRandomSeed())
		name := "broker-cel"
		createNamespace(namespace)

		class := "internal"
		broker := &mesheryv1alpha1.Broker{
			TypeMeta:   metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testBrokerKind},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: mesheryv1alpha1.BrokerSpec{
				Size: 1,
				Service: mesheryv1alpha1.BrokerServiceSpec{
					Type:              corev1.ServiceTypeClusterIP,
					LoadBalancerClass: &class,
				},
			},
		}
		err := k8sClient.Create(ctx, broker)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("loadBalancerClass is only valid when service type is LoadBalancer"))
	})

	It("rejects a malformed loadBalancerSourceRanges entry at admission, in every served version", func() {
		namespace := fmt.Sprintf("broker-cidr-%d", GinkgoRandomSeed())
		createNamespace(namespace)

		newBroker := func(version string, ranges ...interface{}) *unstructured.Unstructured {
			broker := &unstructured.Unstructured{Object: map[string]interface{}{
				unstructuredAPIVersionKey: mesheryAPIGroupPrefix + version,
				unstructuredKindKey:       testBrokerKind,
				unstructuredMetadataKey:   map[string]interface{}{unstructuredNameKey: "broker-cidr-" + version, unstructuredNamespaceKey: namespace},
				unstructuredSpecKey: map[string]interface{}{
					"size": int64(1),
					"service": map[string]interface{}{
						"type":                     string(corev1.ServiceTypeLoadBalancer),
						"loadBalancerSourceRanges": ranges,
					},
				},
			}}
			return broker
		}

		for _, version := range servedAdmissionVersions {
			By("a server-side dry run of an unrendered template placeholder fails validation (" + version + ")")
			err := k8sClient.Create(ctx, newBroker(version, "203.0.113.0/24", "${PLAYGROUND_EGRESS_CIDR}"), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), errWantInvalidAdmission, err)
			Expect(err.Error()).To(ContainSubstring("spec.service.loadBalancerSourceRanges[1]"))

			By("IPv4 and IPv6 CIDRs are admitted (" + version + ")")
			Expect(k8sClient.Create(ctx, newBroker(version, "203.0.113.0/24", "2001:db8::/32", "::ffff:192.0.2.1/128"), client.DryRunAll)).To(Succeed())
		}
	})

	It("rejects a malformed externalEndpointOverride at admission, in every served version", func() {
		namespace := fmt.Sprintf("broker-override-%d", GinkgoRandomSeed())
		createNamespace(namespace)

		newBroker := func(version, name, override string) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				unstructuredAPIVersionKey: mesheryAPIGroupPrefix + version,
				unstructuredKindKey:       testBrokerKind,
				unstructuredMetadataKey:   map[string]interface{}{unstructuredNameKey: name, unstructuredNamespaceKey: namespace},
				unstructuredSpecKey: map[string]interface{}{
					"size": int64(1),
					"service": map[string]interface{}{
						"externalEndpointOverride": override,
					},
				},
			}}
		}

		for _, version := range servedAdmissionVersions {
			By("a server-side dry run of a scheme-prefixed endpoint fails validation (" + version + ")")
			err := k8sClient.Create(ctx, newBroker(version, "broker-scheme-"+version, "nats://broker.example.com:4222"), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), errWantInvalidAdmission, err)
			Expect(err.Error()).To(ContainSubstring("spec.service.externalEndpointOverride"))

			By("a server-side dry run of a template placeholder fails validation (" + version + ")")
			err = k8sClient.Create(ctx, newBroker(version, "broker-placeholder-"+version, "${BROKER_ENDPOINT}"), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), errWantInvalidAdmission, err)
			Expect(err.Error()).To(ContainSubstring("spec.service.externalEndpointOverride"))

			By("valid hostnames, IPs, and ports are admitted (" + version + ")")
			Expect(k8sClient.Create(ctx, newBroker(version, "broker-valid-"+version, "broker.example.com:4222"), client.DryRunAll)).To(Succeed())
			Expect(k8sClient.Create(ctx, newBroker(version, "broker-valid-ipv6-"+version, "[2001:db8::1]:4222"), client.DryRunAll)).To(Succeed())
			Expect(k8sClient.Create(ctx, newBroker(version, "broker-valid-fqdn-"+version, "broker.example.com.:04222"), client.DryRunAll)).To(Succeed())
		}
	})

	It("rejects a malformed MeshSync spec.broker.custom.url at admission, in every served version", func() {
		namespace := fmt.Sprintf("meshsync-url-%d", GinkgoRandomSeed())
		createNamespace(namespace)

		newMeshSync := func(version, name, url string) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				unstructuredAPIVersionKey: mesheryAPIGroupPrefix + version,
				unstructuredKindKey:       testMeshSyncKind,
				unstructuredMetadataKey:   map[string]interface{}{unstructuredNameKey: name, unstructuredNamespaceKey: namespace},
				unstructuredSpecKey: map[string]interface{}{
					"broker": map[string]interface{}{
						"custom": map[string]interface{}{
							"url": url,
						},
					},
				},
			}}
		}

		for _, version := range servedAdmissionVersions {
			By("a server-side dry run of an invalid scheme (http://) fails validation (" + version + ")")
			err := k8sClient.Create(ctx, newMeshSync(version, "meshsync-http-"+version, "http://broker:4222"), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), errWantInvalidAdmission, err)
			Expect(err.Error()).To(ContainSubstring("spec.broker.custom.url"))

			By("a server-side dry run of an unrendered template placeholder fails validation (" + version + ")")
			err = k8sClient.Create(ctx, newMeshSync(version, "meshsync-placeholder-"+version, "${PLAYGROUND_NATS_URL}"), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), errWantInvalidAdmission, err)
			Expect(err.Error()).To(ContainSubstring("spec.broker.custom.url"))

			By("valid nats://, tls://, and host:port URLs are admitted (" + version + ")")
			Expect(k8sClient.Create(ctx, newMeshSync(version, "meshsync-valid-nats-"+version, "nats://broker.example.com:4222"), client.DryRunAll)).To(Succeed())
			Expect(k8sClient.Create(ctx, newMeshSync(version, "meshsync-valid-tls-"+version, "tls://[2001:db8::1]:4222"), client.DryRunAll)).To(Succeed())
			Expect(k8sClient.Create(ctx, newMeshSync(version, "meshsync-valid-bare-"+version, "broker.example.com.:04222"), client.DryRunAll)).To(Succeed())
		}
	})

	It("rejects MeshSync when both spec.broker.native and spec.broker.custom.url are set, in every served version", func() {
		const (
			brokerKey       = "broker"
			brokerURLKey    = "url"
			customBrokerKey = "custom"
			nativeBrokerKey = "native"
		)
		namespace := fmt.Sprintf("meshsync-cel-%d", GinkgoRandomSeed())
		createNamespace(namespace)

		newMeshSyncWithBroker := func(version, name string, broker map[string]interface{}) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				unstructuredAPIVersionKey: mesheryAPIGroupPrefix + version,
				unstructuredKindKey:       testMeshSyncKind,
				unstructuredMetadataKey:   map[string]interface{}{unstructuredNameKey: name, unstructuredNamespaceKey: namespace},
				unstructuredSpecKey: map[string]interface{}{
					brokerKey: broker,
				},
			}}
		}

		for _, version := range servedAdmissionVersions {
			By("rejecting combined native and custom.url (" + version + ")")
			err := k8sClient.Create(ctx, newMeshSyncWithBroker(version, "meshsync-both-"+version, map[string]interface{}{
				nativeBrokerKey: map[string]interface{}{"name": "meshery-broker", "namespace": namespace},
				customBrokerKey: map[string]interface{}{brokerURLKey: "nats://external-nats:4222"},
			}), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), errWantInvalidAdmission, err)
			Expect(err.Error()).To(ContainSubstring("mutually exclusive"))

			By("admitting native-only and custom-only broker specs (" + version + ")")
			Expect(k8sClient.Create(ctx, newMeshSyncWithBroker(version, "meshsync-native-"+version, map[string]interface{}{
				nativeBrokerKey: map[string]interface{}{"name": "meshery-broker", "namespace": namespace},
			}), client.DryRunAll)).To(Succeed())
			Expect(k8sClient.Create(ctx, newMeshSyncWithBroker(version, "meshsync-custom-"+version, map[string]interface{}{
				customBrokerKey: map[string]interface{}{brokerURLKey: "nats://external-nats:4222"},
			}), client.DryRunAll)).To(Succeed())
		}
	})

	It("re-reconciles MeshSync and recreates the mirrored auth Secret when deleted out-of-band", func() {
		secretToken := "envtest-secret-token"
		brokerNs := fmt.Sprintf("broker-auth-ns-%d", GinkgoRandomSeed())
		meshsyncNs := fmt.Sprintf("meshsync-auth-ns-%d", GinkgoRandomSeed())
		createNamespace(brokerNs)
		createNamespace(meshsyncNs)

		brokerAuthSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: brokerNs,
			},
			Data: map[string][]byte{authTokenKey: []byte(secretToken)},
		}
		Expect(k8sClient.Create(ctx, brokerAuthSecret)).To(Succeed())

		brokerSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: brokerNs,
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}},
			},
		}
		Expect(k8sClient.Create(ctx, brokerSvc)).To(Succeed())

		broker := &mesheryv1alpha1.Broker{
			TypeMeta:   metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testBrokerKind},
			ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: brokerNs},
			Spec:       mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		meshsync := &mesheryv1alpha1.MeshSync{
			TypeMeta: metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testMeshSyncKind},
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: meshsyncNs,
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Native: mesheryv1alpha1.NativeMeshsyncBroker{
						Name:      testBrokerName,
						Namespace: brokerNs,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

		mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: meshsyncNs}
		By("waiting for MeshSync controller to mirror the auth Secret into MeshSync's namespace")
		Eventually(func(g Gomega) {
			mirror := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, mirrorKey, mirror)).To(Succeed())
			g.Expect(string(mirror.Data[authTokenKey])).To(Equal(secretToken))
			ownerRef := metav1.GetControllerOf(mirror)
			g.Expect(ownerRef).ToNot(BeNil())
			g.Expect(ownerRef.Name).To(Equal(testMeshSyncName))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("driving MeshSync Deployment rollout status because envtest has no kubelet")
		deployKey := types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}
		Eventually(func() error {
			deploy := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, deployKey, deploy); err != nil {
				return err
			}
			deploy.Status.ObservedGeneration = deploy.Generation
			deploy.Status.Replicas = 1
			deploy.Status.ReadyReplicas = 1
			deploy.Status.UpdatedReplicas = 1
			return k8sClient.Status().Update(ctx, deploy)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		By("waiting for MeshSync to become Ready")
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.MeshSync{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
			g.Expect(ready).ToNot(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("deleting the mirrored Secret out-of-band")
		mirror := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, mirrorKey, mirror)).To(Succeed())
		Expect(k8sClient.Delete(ctx, mirror)).To(Succeed())

		By("verifying Owns(&corev1.Secret{}) re-enqueues MeshSync and recreates the mirrored Secret")
		Eventually(func(g Gomega) {
			recreated := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, mirrorKey, recreated)).To(Succeed())
			g.Expect(string(recreated.Data[authTokenKey])).To(Equal(secretToken))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("switching MeshSync to a custom broker URL deletes the mirrored auth Secret")
		Eventually(func() error {
			current := &mesheryv1alpha1.MeshSync{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}, current); err != nil {
				return err
			}
			current.Spec.Broker = mesheryv1alpha1.MeshsyncBroker{
				Custom: mesheryv1alpha1.CustomMeshsyncBroker{
					URL: testNatsURL,
				},
			}
			return k8sClient.Update(ctx, current)
		}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, mirrorKey, &corev1.Secret{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("re-reconciles cross-namespace MeshSync and updates the mirrored auth Secret when the source Secret rotates", func() {
		initialToken := "initial-secret-token"
		rotatedToken := "rotated-secret-token"
		brokerNs := fmt.Sprintf("broker-rot-ns-%d", GinkgoRandomSeed())
		meshsyncNs := fmt.Sprintf("meshsync-rot-ns-%d", GinkgoRandomSeed())
		createNamespace(brokerNs)
		createNamespace(meshsyncNs)

		brokerAuthSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: brokerNs,
			},
			Data: map[string][]byte{authTokenKey: []byte(initialToken)},
		}
		Expect(k8sClient.Create(ctx, brokerAuthSecret)).To(Succeed())

		brokerSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: brokerNs,
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}},
			},
		}
		Expect(k8sClient.Create(ctx, brokerSvc)).To(Succeed())

		broker := &mesheryv1alpha1.Broker{
			TypeMeta:   metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testBrokerKind},
			ObjectMeta: metav1.ObjectMeta{Name: testBrokerName, Namespace: brokerNs},
			Spec:       mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		meshsync := &mesheryv1alpha1.MeshSync{
			TypeMeta: metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testMeshSyncKind},
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: meshsyncNs,
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Native: mesheryv1alpha1.NativeMeshsyncBroker{
						Name:      testBrokerName,
						Namespace: brokerNs,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

		mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: meshsyncNs}
		By("waiting for MeshSync controller to mirror the initial auth Secret into MeshSync's namespace")
		Eventually(func(g Gomega) {
			mirror := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, mirrorKey, mirror)).To(Succeed())
			g.Expect(string(mirror.Data[authTokenKey])).To(Equal(initialToken))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("driving MeshSync Deployment rollout status because envtest has no kubelet")
		deployKey := types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}
		Eventually(func() error {
			deploy := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, deployKey, deploy); err != nil {
				return err
			}
			deploy.Status.ObservedGeneration = deploy.Generation
			deploy.Status.Replicas = 1
			deploy.Status.ReadyReplicas = 1
			deploy.Status.UpdatedReplicas = 1
			return k8sClient.Status().Update(ctx, deploy)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		By("waiting for MeshSync to become Ready")
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.MeshSync{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
			g.Expect(ready).ToNot(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("rotating the source auth Secret in the Broker namespace")
		Eventually(func() error {
			src := &corev1.Secret{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: brokerNs}, src); err != nil {
				return err
			}
			src.Data[authTokenKey] = []byte(rotatedToken)
			return k8sClient.Update(ctx, src)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		By("verifying the source auth Secret watch re-enqueues MeshSync and updates the mirrored Secret")
		Eventually(func(g Gomega) {
			mirror := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, mirrorKey, mirror)).To(Succeed())
			g.Expect(string(mirror.Data[authTokenKey])).To(Equal(rotatedToken))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("restarts NATS when an auth Secret that another controller owns gets a new token", func() {
		namespace := fmt.Sprintf("broker-external-secret-%d", GinkgoRandomSeed())
		createNamespace(namespace)

		By("creating the auth Secret under an ExternalSecret, which keeps it as controller")
		external := true
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "external-secrets.io/v1beta1",
					Kind:       "ExternalSecret",
					Name:       "nats-auth",
					UID:        "external-secret-uid",
					Controller: &external,
				}},
			},
			Data: map[string][]byte{authTokenKey: []byte("external-one")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		broker := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-external-secret", Namespace: namespace},
			Spec:       mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		statefulSetKey := types.NamespacedName{Name: natsObjectName, Namespace: namespace}
		expectHash := func(token string) {
			Eventually(func(g Gomega) {
				statefulSet := &appsv1.StatefulSet{}
				g.Expect(k8sClient.Get(ctx, statefulSetKey, statefulSet)).To(Succeed())
				g.Expect(statefulSet.Spec.Template.Annotations).To(HaveKeyWithValue(
					brokerpackage.AuthHashAnnotation, brokerpackage.AuthHash([]byte(token))))
			}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
		}
		expectHash("external-one")

		By("driving the NATS rollout to completion because envtest has no kubelet, so the Broker settles")
		one := int32(1)
		Eventually(func() error {
			current := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, statefulSetKey, current); err != nil {
				return err
			}
			current.Status.ObservedGeneration = current.Generation
			current.Status.Replicas, current.Status.ReadyReplicas, current.Status.UpdatedReplicas = one, one, one
			current.Status.CurrentRevision, current.Status.UpdateRevision = "external-one", "external-one"
			return k8sClient.Status().Update(ctx, current)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: broker.Name, Namespace: namespace}, current)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, "Ready")).To(BeTrue())
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("letting the health retries queued before the rollout finished run out")
		Consistently(func(g Gomega) {
			statefulSet := &appsv1.StatefulSet{}
			g.Expect(k8sClient.Get(ctx, statefulSetKey, statefulSet)).To(Succeed())
			g.Expect(statefulSet.Spec.Template.Annotations).To(HaveKeyWithValue(
				brokerpackage.AuthHashAnnotation, brokerpackage.AuthHash([]byte("external-one"))))
		}, 7*time.Second, 500*time.Millisecond).Should(Succeed())

		By("rotating the token the way the external controller would")
		Eventually(func() error {
			current := &corev1.Secret{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: namespace}, current); err != nil {
				return err
			}
			current.Data = map[string][]byte{authTokenKey: []byte("external-two")}
			return k8sClient.Update(ctx, current)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())
		expectHash("external-two")

		current := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: namespace}, current)).To(Succeed())
		Expect(metav1.GetControllerOf(current).Kind).To(Equal("ExternalSecret"))
	})

	It("reports ReconciliationFailed when the broker auth Secret has no token and recovers when repaired", func() {
		brokerNs := fmt.Sprintf("br-token-guard-%d", GinkgoRandomSeed())
		meshsyncNs := fmt.Sprintf("ms-token-guard-%d", GinkgoRandomSeed())
		createNamespace(brokerNs)
		createNamespace(meshsyncNs)

		repairedToken := "repaired-secret-token"

		brokerAuthSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      brokerpackage.AuthSecretName,
				Namespace: brokerNs,
			},
			Data: map[string][]byte{},
		}
		Expect(k8sClient.Create(ctx, brokerAuthSecret)).To(Succeed())

		brokerSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      natsObjectName,
				Namespace: brokerNs,
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}},
			},
		}
		Expect(k8sClient.Create(ctx, brokerSvc)).To(Succeed())

		meshsync := &mesheryv1alpha1.MeshSync{
			TypeMeta: metav1.TypeMeta{APIVersion: testAPIVersion, Kind: testMeshSyncKind},
			ObjectMeta: metav1.ObjectMeta{
				Name:      testMeshSyncName,
				Namespace: meshsyncNs,
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Native: mesheryv1alpha1.NativeMeshsyncBroker{
						Namespace: brokerNs,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

		mirrorKey := types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: meshsyncNs}
		By("asserting no mirrored secret is created while the broker token is missing")
		Consistently(func() bool {
			mirror := &corev1.Secret{}
			return apierrors.IsNotFound(k8sClient.Get(ctx, mirrorKey, mirror))
		}, time.Second, 100*time.Millisecond).Should(BeTrue())

		wantReason := "ReconciliationFailed"
		By("verifying MeshSync reports ReconciliationFailed with structured error")
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.MeshSync{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
			g.Expect(ready).ToNot(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(wantReason))
			g.Expect(ready.Message).To(ContainSubstring("does not contain a valid token"))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("repairing the source auth Secret with a valid token")
		Eventually(func() error {
			src := &corev1.Secret{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: brokerpackage.AuthSecretName, Namespace: brokerNs}, src); err != nil {
				return err
			}
			src.Data = map[string][]byte{authTokenKey: []byte(repairedToken)}
			return k8sClient.Update(ctx, src)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		By("verifying the source auth Secret watch re-enqueues MeshSync and creates the mirrored Secret")
		Eventually(func(g Gomega) {
			mirror := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, mirrorKey, mirror)).To(Succeed())
			g.Expect(string(mirror.Data[authTokenKey])).To(Equal(repairedToken))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		By("simulating MeshSync rollout status in envtest")
		deployKey := types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}
		Eventually(func() error {
			deploy := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, deployKey, deploy); err != nil {
				return err
			}
			deploy.Status.ObservedGeneration = deploy.Generation
			deploy.Status.Replicas = 1
			deploy.Status.ReadyReplicas = 1
			deploy.Status.UpdatedReplicas = 1
			return k8sClient.Status().Update(ctx, deploy)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		By("waiting for MeshSync to self-heal and become Ready")
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.MeshSync{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testMeshSyncName, Namespace: meshsyncNs}, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
			g.Expect(ready).ToNot(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})
})

var _ = Describe("Broker upgrade cleanup", func() {
	It("cleans up legacy broker resources after publishing the replacement endpoint", func() {
		ctx := context.Background()
		namespace := fmt.Sprintf("broker-migration-%d", GinkgoRandomSeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		broker := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{Name: "custom-broker", Namespace: namespace},
			Spec:       mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())
		owner := metav1.NewControllerRef(broker, mesheryv1alpha1.GroupVersion.WithKind("Broker"))
		labels := legacyBrokerTestLabels()
		one := int32(1)
		old := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: broker.Name, Namespace: namespace, Labels: labels, OwnerReferences: []metav1.OwnerReference{*owner}},
			Spec: appsv1.StatefulSetSpec{
				Replicas: &one, ServiceName: broker.Name, Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "nats", Image: "nats:2.8.2-alpine3.15"}}}},
			},
		}
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: broker.Name, Namespace: namespace, Labels: labels, OwnerReferences: []metav1.OwnerReference{*owner}},
			Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Selector: labels, Ports: []corev1.ServicePort{{Name: testNatsClientPort, Port: 4222}}},
		}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		Expect(k8sClient.Create(ctx, service)).To(Succeed())
		newKey := types.NamespacedName{Name: natsObjectName, Namespace: namespace}
		Eventually(func() error {
			return k8sClient.Get(ctx, newKey, &appsv1.StatefulSet{})
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		By("retaining old resources while the replacement is unready")
		Consistently(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: broker.Name, Namespace: namespace}, &corev1.Service{})
		}, time.Second, 100*time.Millisecond).Should(Succeed())
		By("driving the replacement rollout status because envtest has no kubelet")
		Eventually(func() error {
			current := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, newKey, current); err != nil {
				return err
			}
			current.Status.ObservedGeneration = current.Generation
			current.Status.Replicas, current.Status.ReadyReplicas, current.Status.UpdatedReplicas = one, one, one
			current.Status.CurrentRevision, current.Status.UpdateRevision = "replacement", "replacement"
			return k8sClient.Status().Update(ctx, current)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())
		By("publishing the new endpoint and removing only obsolete owned children")
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: broker.Name, Namespace: namespace}, current)).To(Succeed())
			g.Expect(current.Status.Endpoint.Internal).ToNot(BeEmpty())
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: broker.Name, Namespace: namespace}, &appsv1.StatefulSet{}))).To(BeTrue())
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: broker.Name, Namespace: namespace}, &corev1.Service{}))).To(BeTrue())
			g.Expect(k8sClient.Get(ctx, newKey, &appsv1.StatefulSet{})).To(Succeed())
			g.Expect(k8sClient.Get(ctx, newKey, &corev1.Service{})).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})
	It("checks stored Secret defaults, environment ordering and duplicate definitions", func() {
		ctx := context.Background()
		namespace := fmt.Sprintf("broker-env-semantic-%d", GinkgoRandomSeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		f := newBrokerCleanupFixture()
		deployment := f.addMeshSync()
		want := deployment.Spec.Template.Spec.Containers[0].DeepCopy()
		deployment.Namespace = namespace
		deployment.OwnerReferences = nil
		deployment.Generation = 0
		optional := false
		brokerCleanupTestEnv(&deployment.Spec.Template.Spec.Containers[0], testNatsTokenEnv).ValueFrom.SecretKeyRef.Optional = &optional
		Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
		stored := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: namespace}, stored)).To(Succeed())
		selector := brokerCleanupTestEnv(&stored.Spec.Template.Spec.Containers[0], testNatsTokenEnv).ValueFrom.SecretKeyRef
		Expect(selector.Optional).ToNot(BeNil())
		Expect(*selector.Optional).To(BeFalse())
		Expect(brokerEnvMatches(*want, stored.Spec.Template.Spec.Containers)).To(BeTrue())

		By("rejecting an API-stored URL placed before its token reference")
		container := &stored.Spec.Template.Spec.Containers[0]
		tokenEnv := brokerCleanupTestEnv(container, testNatsTokenEnv)
		urlEnv := brokerCleanupTestEnv(container, testBrokerURLEnv)
		*tokenEnv, *urlEnv = *urlEnv, *tokenEnv
		Expect(k8sClient.Update(ctx, stored)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: namespace}, stored)).To(Succeed())
		Expect(brokerEnvMatches(*want, stored.Spec.Template.Spec.Containers)).To(BeFalse())

		By("rejecting an API-stored duplicate URL that overrides the earlier value")
		stored.Spec.Template.Spec.Containers[0].Env = want.DeepCopy().Env
		stored.Spec.Template.Spec.Containers[0].Env = append(stored.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{Name: testBrokerURLEnv, Value: testOldBrokerURL})
		Expect(k8sClient.Update(ctx, stored)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: namespace}, stored)).To(Succeed())
		Expect(brokerEnvMatches(*want, stored.Spec.Template.Spec.Containers)).To(BeFalse())
	})

	//nolint:gosec // G101: fixture URLs test userinfo sanitization, not credentials
	It("sanitizes userinfo credentials in status.publishingTo while keeping authenticated BROKER_URL on deployment", func() {
		ctx := context.Background()
		namespace := fmt.Sprintf("meshsync-sanitize-%d", GinkgoRandomSeed())
		name := "meshsync-custom-userinfo"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())

		const (
			rawURLWithUserinfo   = "nats://user:pass@external-nats.corp.example.com:4222"
			expectedSanitizedURL = "nats://external-nats.corp.example.com:4222"
		)

		meshsync := &mesheryv1alpha1.MeshSync{
			TypeMeta: metav1.TypeMeta{
				APIVersion: testAPIVersion,
				Kind:       testMeshSyncKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size: 1,
				Broker: mesheryv1alpha1.MeshsyncBroker{
					Custom: mesheryv1alpha1.CustomMeshsyncBroker{
						URL: rawURLWithUserinfo,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

		meshsyncKey := types.NamespacedName{Name: name, Namespace: namespace}
		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.MeshSync{}
			g.Expect(k8sClient.Get(ctx, meshsyncKey, current)).To(Succeed())
			g.Expect(current.Status.PublishingTo).To(Equal(expectedSanitizedURL),
				"status.publishingTo must be stripped of userinfo credentials")
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())

		deploymentKey := types.NamespacedName{Name: name, Namespace: namespace}
		Eventually(func(g Gomega) {
			deployment := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			g.Expect(deployment.Spec.Template.Spec.Containers).ToNot(BeEmpty())
			var foundBrokerURL bool
			for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
				if env.Name == testBrokerURLEnv {
					foundBrokerURL = true
					g.Expect(env.Value).To(Equal(rawURLWithUserinfo),
						"Deployment container BROKER_URL env must retain authenticated URL")
				}
			}
			g.Expect(foundBrokerURL).To(BeTrue())
		}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
	})
})

var _ = Describe("WS-7 lifecycle transitions", func() {
	It("publishes LoadBalancer external endpoint when ingress arrives asynchronously", func() {
		ctx := context.Background()
		namespace := fmt.Sprintf("lb-delayed-%d", GinkgoRandomSeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())

		broker := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{Name: "ws7-lb-broker", Namespace: namespace},
			Spec: mesheryv1alpha1.BrokerSpec{
				Size:    1,
				Service: mesheryv1alpha1.BrokerServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
			},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		natsKey := types.NamespacedName{Name: natsObjectName, Namespace: namespace}
		brokerKey := types.NamespacedName{Name: broker.Name, Namespace: namespace}
		one := int32(1)

		By("driving StatefulSet readiness before LoadBalancer ingress is assigned")
		Eventually(func() error {
			sts := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, natsKey, sts); err != nil {
				return err
			}
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = one, one, one
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = "rev-1", "rev-1"
			return k8sClient.Status().Update(ctx, sts)
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, brokerKey, current)).To(Succeed())
			g.Expect(current.Status.Endpoint.Internal).ToNot(BeEmpty())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Consistently(func(g Gomega) {
			current := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, brokerKey, current)).To(Succeed())
			g.Expect(current.Status.Endpoint.External).To(BeEmpty(),
				"external endpoint must stay empty while LoadBalancer ingress is pending")
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

		By("assigning a LoadBalancer IP and verifying BrokerReconciler publishes it")
		Eventually(func() error {
			svc := &corev1.Service{}
			if err := k8sClient.Get(ctx, natsKey, svc); err != nil {
				return err
			}
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.42"}}
			return k8sClient.Status().Update(ctx, svc)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, brokerKey, current)).To(Succeed())
			g.Expect(current.Status.Endpoint.External).To(Equal("203.0.113.42:4222"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		By("updating LoadBalancer ingress to a hostname and verifying endpoint propagation")
		Eventually(func() error {
			svc := &corev1.Service{}
			if err := k8sClient.Get(ctx, natsKey, svc); err != nil {
				return err
			}
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "lb.example.internal"}}
			return k8sClient.Status().Update(ctx, svc)
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			current := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, brokerKey, current)).To(Succeed())
			g.Expect(current.Status.Endpoint.External).To(Equal("lb.example.internal:4222"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("clears legacy finalizers and completes deletion for Broker and MeshSync", func() {
		ctx := context.Background()
		namespace := fmt.Sprintf("finalizer-delete-%d", GinkgoRandomSeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())

		broker := &mesheryv1alpha1.Broker{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "ws7-del-broker",
				Namespace:  namespace,
				Finalizers: []string{brokerFinalizer},
			},
			Spec: mesheryv1alpha1.BrokerSpec{Size: 1},
		}
		Expect(k8sClient.Create(ctx, broker)).To(Succeed())

		meshsync := &mesheryv1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "ws7-del-meshsync",
				Namespace:  namespace,
				Finalizers: []string{meshsyncFinalizer},
			},
			Spec: mesheryv1alpha1.MeshSyncSpec{
				Size:   1,
				Broker: mesheryv1alpha1.MeshsyncBroker{Native: mesheryv1alpha1.NativeMeshsyncBroker{Name: broker.Name, Namespace: namespace}},
			},
		}
		Expect(k8sClient.Create(ctx, meshsync)).To(Succeed())

		brokerKey := types.NamespacedName{Name: broker.Name, Namespace: namespace}
		meshsyncKey := types.NamespacedName{Name: meshsync.Name, Namespace: namespace}

		Eventually(func(g Gomega) {
			b := &mesheryv1alpha1.Broker{}
			g.Expect(k8sClient.Get(ctx, brokerKey, b)).To(Succeed())
			g.Expect(b.GetFinalizers()).ToNot(ContainElement(brokerFinalizer))
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: natsObjectName, Namespace: namespace}, &appsv1.StatefulSet{})).To(Succeed())

			ms := &mesheryv1alpha1.MeshSync{}
			g.Expect(k8sClient.Get(ctx, meshsyncKey, ms)).To(Succeed())
			g.Expect(ms.GetFinalizers()).ToNot(ContainElement(meshsyncFinalizer))
			g.Expect(k8sClient.Get(ctx, meshsyncKey, &appsv1.Deployment{})).To(Succeed())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

		// Envtest runs kube-apiserver without kube-controller-manager, so OwnerReference
		// garbage collection of child objects does not run here; verify that CR deletion
		// itself completes cleanly and does not wedge on finalizers.
		Expect(k8sClient.Delete(ctx, meshsync)).To(Succeed())
		Expect(k8sClient.Delete(ctx, broker)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, meshsyncKey, &mesheryv1alpha1.MeshSync{}))).To(BeTrue())
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, brokerKey, &mesheryv1alpha1.Broker{}))).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
