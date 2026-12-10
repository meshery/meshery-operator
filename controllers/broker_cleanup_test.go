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

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
)

func TestCleanupObsoleteBrokerResourcesNilGuards(t *testing.T) {
	ctx := context.Background()

	var nilReconciler *BrokerReconciler
	if requeue, err := nilReconciler.cleanupObsoleteBrokerResources(ctx, &mesheryv1alpha1.Broker{}); err != nil || requeue != 0 {
		t.Fatalf("expected (0, nil) for nil reconciler, got (%v, %v)", requeue, err)
	}

	r := &BrokerReconciler{}
	if requeue, err := r.cleanupObsoleteBrokerResources(ctx, nil); err != nil || requeue != 0 {
		t.Fatalf("expected (0, nil) for nil broker, got (%v, %v)", requeue, err)
	}

	if requeue, err := r.cleanupObsoleteBrokerResources(ctx, &mesheryv1alpha1.Broker{}); err != nil || requeue != 0 {
		t.Fatalf("expected (0, nil) for broker without UID, got (%v, %v)", requeue, err)
	}
}
