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

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestServerSideApply(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	const manager = "test-manager"
	var sent *unstructured.Unstructured
	options := &client.ApplyOptions{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			applied, ok := obj.(runtime.Unstructured)
			if !ok {
				t.Fatalf("unexpected apply configuration %T", obj)
			}
			content := applied.UnstructuredContent()
			sent = &unstructured.Unstructured{Object: runtime.DeepCopyJSON(content)}
			options.ApplyOptions(opts)
			// Simulate the API server's response.
			return unstructured.SetNestedField(content, int64(1), "status", "readyReplicas")
		},
	}).Build()

	obj := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "apply-target", Namespace: "apply-namespace"}}
	if err := serverSideApply(context.Background(), c, scheme, obj, manager); err != nil {
		t.Fatal(err)
	}

	if sent == nil {
		t.Fatal("Apply was not called")
	}
	if got, want := sent.GroupVersionKind(), appsv1.SchemeGroupVersion.WithKind(statefulSetKind); got != want {
		t.Errorf("applied GroupVersionKind = %v, want %v", got, want)
	}
	if sent.GetName() != "apply-target" || sent.GetNamespace() != "apply-namespace" {
		t.Errorf("applied object = %s/%s, want apply-namespace/apply-target", sent.GetNamespace(), sent.GetName())
	}
	if options.FieldManager != manager {
		t.Errorf("field manager = %q, want %q", options.FieldManager, manager)
	}
	if options.Force == nil || !*options.Force {
		t.Error("ForceOwnership was not set")
	}
	if obj.Status.ReadyReplicas != 1 {
		t.Errorf("response was not written back: readyReplicas = %d, want 1", obj.Status.ReadyReplicas)
	}
}
