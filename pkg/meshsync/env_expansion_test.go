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

package meshsync

import (
	"strings"
	"testing"

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// expandEnvValue resolves one env value the way the kubelet does before it
// starts a container (k8s.io/kubernetes/third_party/forked/golang/expansion,
// which cannot be imported here): "$$" becomes "$", "$(VAR)" becomes the
// variable when it is known and stays as written when it is not, and any other
// "$" is kept.
func expandEnvValue(input string, vars map[string]string) string {
	var out strings.Builder
	for i := 0; i < len(input); i++ {
		if input[i] != '$' || i+1 == len(input) {
			out.WriteByte(input[i])
			continue
		}
		switch next := input[i+1]; next {
		case '$':
			out.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(input[i+2:], ')')
			if end < 0 {
				out.WriteString("$(")
				i++
				continue
			}
			name := input[i+2 : i+2+end]
			if value, ok := vars[name]; ok {
				out.WriteString(value)
			} else {
				out.WriteString("$(" + name + ")")
			}
			i += end + 2
		default:
			out.WriteByte('$')
			out.WriteByte(next)
			i++
		}
	}
	return out.String()
}

// brokerURLInContainer returns the BROKER_URL the MeshSync process sees: the
// env list is resolved in order, each value expanded with the variables
// defined before it and the service variables of the pod's namespace.
func brokerURLInContainer(t *testing.T, m *mesheryv1alpha1.MeshSync, tokenSecret string, secretValues, serviceEnv map[string]string) string {
	t.Helper()
	dep, ok := GetServerObject(m, tokenSecret).(*appsv1.Deployment)
	if !ok {
		t.Fatal(errNotDeployment)
	}
	vars := map[string]string{}
	for name, value := range serviceEnv {
		vars[name] = value
	}
	for _, env := range dep.Spec.Template.Spec.Containers[0].Env {
		if env.ValueFrom != nil {
			vars[env.Name] = secretValues[env.Name]
			continue
		}
		vars[env.Name] = expandEnvValue(env.Value, vars)
	}
	return vars[brokerURLEnv]
}

// TestBrokerURLSurvivesEnvExpansion verifies MeshSync receives the custom
// broker URL exactly as the user wrote it. "$" is a valid character in the
// password of spec.broker.custom.url, and Kubernetes rewrites "$$" and
// "$(VAR)" in env values, so the builder has to escape the URL it stores.
//
//nolint:gosec // G101: fixture URLs with placeholder userinfo, not credentials
func TestBrokerURLSurvivesEnvExpansion(t *testing.T) {
	serviceEnv := map[string]string{"KUBERNETES_SERVICE_HOST": "10.96.0.1"}

	for name, customURL := range map[string]string{
		"double dollar in the password":      "nats://meshsync:Pa$$w0rd@nats.example.com:4222",
		"variable reference in the password": "nats://meshsync:$(KUBERNETES_SERVICE_HOST)@nats.example.com:4222",
		"single dollar in the password":      "nats://meshsync:pa$word@nats.example.com:4222",
		"dollar at the end of the password":  "tls://meshsync:secret$@nats.example.com:4222",
		"no dollar":                          "nats://meshsync:secret@nats.example.com:4222",
		"escaped dollar before a reference":  "nats://meshsync:$$$(KUBERNETES_SERVICE_HOST)@nats.example.com:4222",
	} {
		t.Run(name, func(t *testing.T) {
			m := &mesheryv1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{Name: testObjName, Namespace: testObjName},
				Spec: mesheryv1alpha1.MeshSyncSpec{Broker: mesheryv1alpha1.MeshsyncBroker{
					Custom: mesheryv1alpha1.CustomMeshsyncBroker{URL: customURL},
				}},
			}
			if got := brokerURLInContainer(t, m, "", nil, serviceEnv); got != customURL {
				t.Errorf("MeshSync would connect with BROKER_URL %q, want the configured %q", got, customURL)
			}
		})
	}

	// The operator's own $(NATS_TOKEN) reference must still be expanded.
	t.Run("native broker token reference is expanded", func(t *testing.T) {
		m := &mesheryv1alpha1.MeshSync{
			ObjectMeta: metav1.ObjectMeta{Name: testObjName, Namespace: testObjName},
			Status:     mesheryv1alpha1.MeshSyncStatus{PublishingTo: "nats://10.96.0.10:4222"},
		}
		secretValues := map[string]string{natsTokenEnv: "t0ken"}
		want := "nats://t0ken@10.96.0.10:4222"
		if got := brokerURLInContainer(t, m, "meshery-nats-auth", secretValues, serviceEnv); got != want {
			t.Errorf("MeshSync would connect with BROKER_URL %q, want %q", got, want)
		}
	})
}
