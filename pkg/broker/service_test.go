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

package broker

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	"github.com/meshery/meshery-operator/pkg/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const movingLatest = "latest"

func TestApplyServiceSpec(t *testing.T) {
	lb := corev1.ServiceTypeLoadBalancer
	class := "internal"

	t.Run("unset type keeps the chart default (ClusterIP)", func(t *testing.T) {
		svc := &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP}}
		applyServiceSpec(svc, mesheryv1alpha1.BrokerServiceSpec{})
		if svc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Errorf("type = %q, want ClusterIP (no implicit LoadBalancer)", svc.Spec.Type)
		}
	})

	t.Run("unset type sets explicit ClusterIP on template with empty type", func(t *testing.T) {
		svc := &corev1.Service{}
		applyServiceSpec(svc, mesheryv1alpha1.BrokerServiceSpec{})
		if svc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Errorf("type = %q, want ClusterIP", svc.Spec.Type)
		}

		_, clientSvc := findStatefulSetAndClientService(GetObjects(brokerFixture(1, "")))
		if clientSvc == nil || clientSvc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Errorf("rendered client Service type = %v, want ClusterIP", clientSvc)
		}
	})

	t.Run("explicit ClusterIP overrides and ignores LB-only fields", func(t *testing.T) {
		svc := &corev1.Service{Spec: corev1.ServiceSpec{Type: lb}}
		applyServiceSpec(svc, mesheryv1alpha1.BrokerServiceSpec{
			Type:              corev1.ServiceTypeClusterIP,
			LoadBalancerClass: &class,
			Annotations:       map[string]string{"a": "b"},
		})
		if svc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Errorf("type = %q, want ClusterIP", svc.Spec.Type)
		}
		if svc.Spec.LoadBalancerClass != nil {
			t.Errorf("loadBalancerClass must not be applied for ClusterIP")
		}
		if svc.Annotations["a"] != "b" {
			t.Errorf("annotation a = %q, want b", svc.Annotations["a"])
		}
	})

	t.Run("LoadBalancer applies class and source ranges", func(t *testing.T) {
		svc := &corev1.Service{Spec: corev1.ServiceSpec{Type: lb}}
		applyServiceSpec(svc, mesheryv1alpha1.BrokerServiceSpec{
			Type:                     lb,
			LoadBalancerClass:        &class,
			LoadBalancerSourceRanges: []string{"10.0.0.0/8"},
		})
		if svc.Spec.LoadBalancerClass == nil || *svc.Spec.LoadBalancerClass != class {
			t.Errorf("loadBalancerClass = %v, want %q", svc.Spec.LoadBalancerClass, class)
		}
		if len(svc.Spec.LoadBalancerSourceRanges) != 1 {
			t.Errorf("sourceRanges = %v, want one entry", svc.Spec.LoadBalancerSourceRanges)
		}
	})
}

// TestGetObjectsFromChart verifies the embedded chart decodes and that the
// BrokerSpec overlay is applied to the right objects.
func TestGetObjectsFromChart(t *testing.T) {
	m := brokerFixture(3, corev1.ServiceTypeClusterIP)
	objs := GetObjects(m)
	if len(objs) < 3 {
		t.Fatalf("expected the vendored chart objects, got %d", len(objs))
	}
	for _, o := range objs {
		if o.GetNamespace() != mesheryName {
			t.Errorf("object %q namespace = %q, want %q", o.GetName(), o.GetNamespace(), mesheryName)
		}
	}

	sts, clientSvc := findStatefulSetAndClientService(objs)
	if sts == nil {
		t.Fatalf("no StatefulSet named %q among chart objects", NATSServiceName)
	}
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 3 {
		t.Errorf("StatefulSet replicas = %v, want 3 (from spec.size)", sts.Spec.Replicas)
	}
	if clientSvc == nil {
		t.Fatalf("no client Service named %q among chart objects", NATSServiceName)
	}
	if clientSvc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("client Service type = %q, want ClusterIP (from spec)", clientSvc.Spec.Type)
	}
}

func TestGetObjectsClusteredBroker(t *testing.T) {
	m := brokerFixture(3, corev1.ServiceTypeLoadBalancer)
	m.Namespace = "broker-test"
	objects := GetObjects(m)

	config, headless := clusteredBrokerConfigAndService(t, objects)
	parsed := parseRenderedClusterConfig(t, config)
	assertClusterConfig(t, parsed)
	assertClusterResources(t, objects, headless, m)
}

func TestGetObjectsMaxPayload(t *testing.T) {
	const want = 8 << 20
	for _, size := range []int32{0, 1, 3} {
		config, _ := clusteredBrokerConfigAndService(t, GetObjects(brokerFixture(size, corev1.ServiceTypeClusterIP)))
		if got := parseRenderedClusterConfig(t, config).MaxPayload; got != want {
			t.Errorf("size %d: max_payload = %d, want %d", size, got, want)
		}
	}
}

func clusteredBrokerConfigAndService(t *testing.T, objects []Object) (string, *corev1.Service) {
	t.Helper()

	var headless *corev1.Service
	var config string
	for _, obj := range objects {
		switch obj := obj.(type) {
		case *corev1.ConfigMap:
			if obj.Name == natsConfigName {
				config = obj.Data[natsConfigFile]
			}
		case *corev1.Service:
			if obj.Name == natsHeadlessServiceName {
				headless = obj
			}
		}
	}
	if config == "" || headless == nil {
		t.Fatal("missing NATS config or headless Service")
	}
	return config, headless
}

type renderedClusterConfig struct {
	ServerName    string `json:"server_name"`
	Authorization struct{ Token string }
	Cluster       struct {
		Authorization struct{ User, Password string }
		Routes        string
		Name          string
		Port          int32
		NoAdvertise   bool `json:"no_advertise"`
	}
	MaxPayload int64 `json:"max_payload"`
}

func parseRenderedClusterConfig(t *testing.T, config string) renderedClusterConfig {
	t.Helper()

	// The chart's NATS variables remain unquoted until nats-server expands them.
	// Replace them only for decoding the rendered object in this test.
	var parsed renderedClusterConfig
	jsonConfig := strings.NewReplacer(
		"$SERVER_NAME", `"$SERVER_NAME"`,
		"$NATS_TOKEN", `"$NATS_TOKEN"`,
		"$NATS_ROUTE_PASSWORD", `"$NATS_ROUTE_PASSWORD"`,
		"$NATS_ROUTE_URLS", `"$NATS_ROUTE_URLS"`,
	).Replace(config)
	if err := json.Unmarshal([]byte(jsonConfig), &parsed); err != nil {
		t.Fatalf("decode rendered nats.conf: %v", err)
	}
	return parsed
}

func assertClusterConfig(t *testing.T, parsed renderedClusterConfig) {
	t.Helper()

	if parsed.ServerName != "$SERVER_NAME" || parsed.Authorization.Token != "$NATS_TOKEN" {
		t.Fatal("rendered nats.conf must preserve the chart's server identity and token configuration")
	}
	if parsed.Cluster.Name != "meshery-nats" || parsed.Cluster.Port != 6222 || !parsed.Cluster.NoAdvertise {
		t.Errorf("unexpected cluster settings: %+v", parsed.Cluster)
	}
	if parsed.Cluster.Authorization.User != "meshery-route" || parsed.Cluster.Authorization.Password != "$NATS_ROUTE_PASSWORD" {
		t.Error("cluster authentication must use the route-only password variable")
	}
	if parsed.Cluster.Routes != "$NATS_ROUTE_URLS" {
		t.Error("cluster routes must be expanded from the pod environment")
	}
}

func assertClusterResources(t *testing.T, objects []Object, headless *corev1.Service, m *mesheryv1alpha1.Broker) {
	t.Helper()

	sts, clientService := findStatefulSetAndClientService(objects)
	if sts == nil || clientService == nil {
		t.Fatal("missing StatefulSet or client Service")
	}
	if sts.Spec.ServiceName != headless.Name || headless.Spec.ClusterIP != corev1.ClusterIPNone || !headless.Spec.PublishNotReadyAddresses {
		t.Error("the StatefulSet must use headless DNS with pod addresses published during startup")
	}
	port := corev1.ServicePort{
		Name: "cluster", Port: 6222, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("cluster"),
	}
	if !slices.Contains(headless.Spec.Ports, port) {
		t.Errorf("headless Service ports = %v, want cluster port %+v", headless.Spec.Ports, port)
	}
	for _, port := range clientService.Spec.Ports {
		if port.Port == 6222 || port.TargetPort == intstr.FromString("cluster") {
			t.Errorf("client Service exposes cluster port %+v", port)
		}
	}
	container := natsContainer(t, m)
	if !slices.Contains(container.Ports, corev1.ContainerPort{Name: "cluster", ContainerPort: 6222, Protocol: corev1.ProtocolTCP}) {
		t.Errorf("NATS container ports = %v, want cluster port 6222", container.Ports)
	}
	assertClusterRouteEnv(t, container.Env)
}

func assertClusterRouteEnv(t *testing.T, env []corev1.EnvVar) {
	t.Helper()

	passwordIndex := slices.IndexFunc(env, func(e corev1.EnvVar) bool { return e.Name == "NATS_ROUTE_PASSWORD" })
	routesIndex := slices.IndexFunc(env, func(e corev1.EnvVar) bool { return e.Name == "NATS_ROUTE_URLS" })
	if passwordIndex < 0 || routesIndex <= passwordIndex {
		t.Fatal("route password must be defined before the dependent route URLs")
	}
	wantPassword := corev1.EnvVar{
		Name: "NATS_ROUTE_PASSWORD",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "meshery-nats-route-auth"},
			Key:                  "token",
		}},
	}
	if !reflect.DeepEqual(env[passwordIndex], wantPassword) {
		t.Error("route password must come from the broker-only Secret")
	}

	var routes []string
	if err := json.Unmarshal([]byte(env[routesIndex].Value), &routes); err != nil {
		t.Fatalf("decode route URL template: %v", err)
	}
	wantRoutes := []string{
		"nats://meshery-route:$(NATS_ROUTE_PASSWORD)@meshery-nats-0.meshery-nats-headless:6222",
		"nats://meshery-route:$(NATS_ROUTE_PASSWORD)@meshery-nats-1.meshery-nats-headless:6222",
		"nats://meshery-route:$(NATS_ROUTE_PASSWORD)@meshery-nats-2.meshery-nats-headless:6222",
	}
	if !slices.Equal(routes, wantRoutes) {
		t.Errorf("routes = %v, want %v", routes, wantRoutes)
	}
}

func TestGetObjectsSingleReplicaUsesChartDefaults(t *testing.T) {
	// Exercise repeated rendering after a clustered Broker to detect mutation
	// of the shared template, including slice-backed port fields.
	GetObjects(brokerFixture(3, ""))
	for _, size := range []int32{0, 1} {
		m := brokerFixture(size, "")
		objects := GetObjects(m)
		if len(objects) != len(natsTemplate) {
			t.Fatalf("broker size %d returned %d objects, want %d", size, len(objects), len(natsTemplate))
		}
		foundClientService := false
		for i, template := range natsTemplate {
			want := template.DeepCopyObject().(Object)
			want.SetNamespace(m.Namespace)
			if svc, ok := want.(*corev1.Service); ok && svc.Name == NATSServiceName {
				svc.Spec.Type = corev1.ServiceTypeClusterIP
				foundClientService = true
			}
			if !reflect.DeepEqual(objects[i], want) {
				t.Errorf("broker size %d changed the chart defaults for %s", size, want.GetName())
			}
		}
		if !foundClientService {
			t.Fatalf("broker size %d did not include client Service %s", size, NATSServiceName)
		}
	}
}

// TestChartNatsReadsTokenFromSecret asserts the vendored server reads its token
// from a Secret and carries no committed credentials.
func TestChartNatsReadsTokenFromSecret(t *testing.T) {
	sts, _ := findStatefulSetAndClientService(GetObjects(brokerFixture(1, corev1.ServiceTypeClusterIP)))
	if sts == nil {
		t.Fatal("no StatefulSet among chart objects")
	}
	if !natsContainerReadsToken(sts) {
		t.Errorf("nats container should read NATS_TOKEN from a Secret (no committed credentials)")
	}
}

// TestBrokerImagePinning covers the broker half of the managed-component image
// contract: the chart-rendered default must be an immutable tag (never a
// moving channel tag that would re-point under a running cluster), spec.version
// must be honoured, and the pull policy must follow the tag's mutability.
func TestBrokerImagePinning(t *testing.T) {
	t.Run("chart default is a pinned tag", func(t *testing.T) {
		c := natsContainer(t, brokerFixture(1, corev1.ServiceTypeClusterIP))
		tag, ok := imageTag(c.Image)
		if !ok {
			t.Fatalf("chart-rendered image %q carries no tag", c.Image)
		}
		if utils.MovingTag(tag) {
			t.Errorf("chart-rendered image %q uses a moving tag; bump NATS_CHART_VERSION and re-run make nats-manifests instead", c.Image)
		}
		if c.ImagePullPolicy == corev1.PullAlways {
			t.Errorf("pinned default must not carry imagePullPolicy: Always (got %q)", c.ImagePullPolicy)
		}
	})

	cases := []struct {
		version    string
		wantImage  string
		wantPolicy corev1.PullPolicy
	}{
		{"2.10.22-alpine", "nats:2.10.22-alpine", corev1.PullIfNotPresent},
		// Registry convention: library/nats publishes no v-prefixed tags, so a
		// v-prefixed pin is normalised rather than left to ImagePullBackOff.
		{"v2.10.22", "nats:2.10.22", corev1.PullIfNotPresent},
		{movingLatest, "nats:latest", corev1.PullAlways},
		{"edge-latest", "nats:edge-latest", corev1.PullAlways},
	}
	for _, tc := range cases {
		t.Run("spec.version "+tc.version, func(t *testing.T) {
			m := brokerFixture(1, corev1.ServiceTypeClusterIP)
			m.Spec.Version = tc.version
			c := natsContainer(t, m)
			if c.Image != tc.wantImage {
				t.Errorf("image = %q, want %q", c.Image, tc.wantImage)
			}
			if c.ImagePullPolicy != tc.wantPolicy {
				t.Errorf("imagePullPolicy = %q, want %q", c.ImagePullPolicy, tc.wantPolicy)
			}
		})
	}
}

func TestBrokerImageRepository(t *testing.T) {
	const customNats = "myregistry.corp.internal/nats"
	cases := []struct {
		name       string
		repository string
		version    string
		wantImage  string
		wantPolicy corev1.PullPolicy
	}{
		{
			name:       "custom repo with default chart version",
			repository: customNats,
			version:    "",
			wantImage:  customNats + ":2.15.4-alpine",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "custom repo with explicit version",
			repository: customNats,
			version:    "2.10.22-alpine",
			wantImage:  customNats + ":2.10.22-alpine",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "custom repo with port",
			repository: "registry.internal:5000/nats",
			version:    "v2.10.22",
			wantImage:  "registry.internal:5000/nats:2.10.22",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "custom repo with moving tag",
			repository: customNats,
			version:    movingLatest,
			wantImage:  customNats + ":latest",
			wantPolicy: corev1.PullAlways,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := brokerFixture(1, corev1.ServiceTypeClusterIP)
			m.Spec.Repository = tc.repository
			m.Spec.Version = tc.version
			c := natsContainer(t, m)
			if c.Image != tc.wantImage {
				t.Errorf("image = %q, want %q", c.Image, tc.wantImage)
			}
			if c.ImagePullPolicy != tc.wantPolicy {
				t.Errorf("imagePullPolicy = %q, want %q", c.ImagePullPolicy, tc.wantPolicy)
			}
		})
	}
}

func TestBrokerReloaderImage(t *testing.T) {
	const customReloader = "myregistry.corp.internal/nats-server-config-reloader"
	rawTemplateSts, _ := findStatefulSetAndClientService(natsTemplate)
	var rawReloader corev1.Container
	for _, c := range rawTemplateSts.Spec.Template.Spec.Containers {
		if c.Name == reloaderName {
			rawReloader = c
			break
		}
	}
	defaultTag, ok := imageTag(rawReloader.Image)
	if !ok || defaultTag == "" {
		t.Fatalf("chart default reloader image %q must include a pinned tag", rawReloader.Image)
	}
	if utils.MovingTag(defaultTag) {
		t.Fatalf("chart default reloader image %q must not use a moving tag", rawReloader.Image)
	}

	cases := []struct {
		name       string
		reloader   *mesheryv1alpha1.BrokerReloaderSpec
		wantImage  string
		wantPolicy corev1.PullPolicy
	}{
		{
			name:       "default preserves vendored chart reloader image",
			reloader:   nil,
			wantImage:  reloaderImageRepo + ":" + defaultTag,
			wantPolicy: rawReloader.ImagePullPolicy,
		},
		{
			name:       "custom repo with default chart tag",
			reloader:   &mesheryv1alpha1.BrokerReloaderSpec{Repository: customReloader},
			wantImage:  customReloader + ":" + defaultTag,
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "custom repo with explicit version",
			reloader:   &mesheryv1alpha1.BrokerReloaderSpec{Repository: customReloader, Version: "0.24.0"},
			wantImage:  customReloader + ":0.24.0",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "custom repo with port and v-prefixed version",
			reloader:   &mesheryv1alpha1.BrokerReloaderSpec{Repository: "registry.internal:5000/reloader", Version: "v0.25.0"},
			wantImage:  "registry.internal:5000/reloader:0.25.0",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "custom repo with digest and empty version",
			reloader:   &mesheryv1alpha1.BrokerReloaderSpec{Repository: customReloader + "@sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
			wantImage:  customReloader + "@sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "version override only uses default reloader repo",
			reloader:   &mesheryv1alpha1.BrokerReloaderSpec{Version: "0.24.0"},
			wantImage:  reloaderImageRepo + ":0.24.0",
			wantPolicy: corev1.PullIfNotPresent,
		},
		{
			name:       "moving tag sets PullAlways",
			reloader:   &mesheryv1alpha1.BrokerReloaderSpec{Repository: customReloader, Version: movingLatest},
			wantImage:  customReloader + ":latest",
			wantPolicy: corev1.PullAlways,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := brokerFixture(1, corev1.ServiceTypeClusterIP)
			m.Spec.Repository = "myregistry.corp.internal/nats"
			m.Spec.Version = "2.14.2-alpine"
			m.Spec.Reloader = tc.reloader
			c := reloaderContainer(t, m)
			if c.Image != tc.wantImage {
				t.Errorf("reloader image = %q, want %q", c.Image, tc.wantImage)
			}
			if c.ImagePullPolicy != tc.wantPolicy {
				t.Errorf("reloader imagePullPolicy = %q, want %q", c.ImagePullPolicy, tc.wantPolicy)
			}
			// Verify nats container stays isolated from reloader overrides.
			nats := natsContainer(t, m)
			if nats.Image != "myregistry.corp.internal/nats:2.14.2-alpine" {
				t.Errorf("nats image = %q, want myregistry.corp.internal/nats:2.14.2-alpine", nats.Image)
			}
		})
	}
}

func TestApplyContainerImageDigestGuard(t *testing.T) {
	c := &corev1.Container{
		Name:  reloaderName,
		Image: "natsio/nats-server-config-reloader@sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	}
	applyContainerImage(c, "myregistry.corp.internal/nats-server-config-reloader", "", reloaderImageRepo)
	const want = "myregistry.corp.internal/nats-server-config-reloader"
	if c.Image != want || c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("digest-pinned template got %s/%s, want %s/IfNotPresent", c.Image, c.ImagePullPolicy, want)
	}
}

// reloaderContainer builds the Broker's objects and returns the config-reloader
// sidecar container from the rendered StatefulSet.
func reloaderContainer(t *testing.T, m *mesheryv1alpha1.Broker) corev1.Container {
	t.Helper()
	return containerByName(t, m, reloaderName)
}

// natsContainer builds the Broker's objects and returns the NATS server
// container from the rendered StatefulSet.
func natsContainer(t *testing.T, m *mesheryv1alpha1.Broker) corev1.Container {
	t.Helper()
	return containerByName(t, m, natsName)
}

func containerByName(t *testing.T, m *mesheryv1alpha1.Broker, name string) corev1.Container {
	t.Helper()
	sts, _ := findStatefulSetAndClientService(GetObjects(m))
	if sts == nil {
		t.Fatalf("no StatefulSet named %q among chart objects", NATSServiceName)
	}
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %q container in the rendered StatefulSet", name)
	return corev1.Container{}
}

// imageTag splits the tag off a "repo:tag" reference (the managed images carry
// no registry host, so the last colon is unambiguous).
func imageTag(image string) (string, bool) {
	i := strings.LastIndex(image, ":")
	if i < 0 {
		return "", false
	}
	return image[i+1:], true
}

func brokerFixture(size int32, svcType corev1.ServiceType) *mesheryv1alpha1.Broker {
	m := &mesheryv1alpha1.Broker{}
	m.Name = testBrokerName
	m.Namespace = mesheryName
	m.Spec = mesheryv1alpha1.BrokerSpec{Size: size, Service: mesheryv1alpha1.BrokerServiceSpec{Type: svcType}}
	return m
}

func findStatefulSetAndClientService(objs []Object) (*appsv1.StatefulSet, *corev1.Service) {
	var sts *appsv1.StatefulSet
	var svc *corev1.Service
	for _, o := range objs {
		switch x := o.(type) {
		case *appsv1.StatefulSet:
			if x.Name == NATSServiceName {
				sts = x
			}
		case *corev1.Service:
			if x.Name == NATSServiceName {
				svc = x
			}
		}
	}
	return sts, svc
}

func natsContainerReadsToken(sts *appsv1.StatefulSet) bool {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name != natsName {
			continue
		}
		for _, e := range c.Env {
			if e.Name == "NATS_TOKEN" && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				return true
			}
		}
	}
	return false
}

func TestGenerateToken(t *testing.T) {
	a, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	// tokenPrefix (see broker.go) + 32 random bytes, hex-encoded. Derived from
	// tokenPrefix so it tracks the constant instead of drifting when the prefix
	// changes (it was added after this test and silently broke the old literal 64).
	const wantLen = len(tokenPrefix) + 64
	if len(a) != wantLen {
		t.Errorf("token length = %d, want %d", len(a), wantLen)
	}
	b, _ := GenerateToken()
	if a == b {
		t.Errorf("GenerateToken returned identical tokens")
	}
}

func TestBuildAuthSecret(t *testing.T) {
	s := BuildAuthSecret("meshery", "deadbeef")
	if s.Name != AuthSecretName || s.Namespace != "meshery" {
		t.Errorf("unexpected secret name/namespace: %s/%s", s.Namespace, s.Name)
	}
	if s.StringData["token"] != "deadbeef" {
		t.Errorf("token = %q, want deadbeef", s.StringData["token"])
	}
}
