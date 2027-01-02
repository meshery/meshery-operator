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
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestAuthHash(t *testing.T) {
	one := AuthHash([]byte("t-one"))
	if len(one) != 16 {
		t.Fatalf("AuthHash length = %d, want 16", len(one))
	}
	if again := AuthHash([]byte("t-one")); again != one {
		t.Errorf("AuthHash is not stable: %q, then %q", one, again)
	}
	if two := AuthHash([]byte("t-two")); two == one {
		t.Errorf("AuthHash(t-two) = AuthHash(t-one) = %q; a new token must change the hash", two)
	}
	if route := AuthHash([]byte("t-one"), []byte("r-one")); route == one {
		t.Errorf("adding the route password left the hash at %q", route)
	}
	if AuthHash([]byte("ab"), []byte("c")) == AuthHash([]byte("a"), []byte("bc")) {
		t.Error("credentials split at another place give the same hash")
	}
}

func TestSetAuthHash(t *testing.T) {
	template := &corev1.PodTemplateSpec{}
	SetAuthHash(template, "")
	if template.Annotations != nil {
		t.Errorf("an empty hash set annotations %v", template.Annotations)
	}

	template.Annotations = map[string]string{"keep": "me"}
	SetAuthHash(template, "0123456789abcdef")
	if got := template.Annotations[AuthHashAnnotation]; got != "0123456789abcdef" {
		t.Errorf("%s = %q, want the hash", AuthHashAnnotation, got)
	}
	if template.Annotations["keep"] != "me" {
		t.Errorf("SetAuthHash dropped another annotation: %v", template.Annotations)
	}
}
