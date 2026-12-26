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
	"time"

	"github.com/go-logr/logr"
	"github.com/meshery/meshery-operator/api/v1alpha1"
	meshsyncpackage "github.com/meshery/meshery-operator/pkg/meshsync"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// testReadySuccessReason is the reason a completed reconciliation records on
// Ready, kept in one place so the literal does not trip golangci-lint goconst.
const testReadySuccessReason = "ReconciliationSuccessful"

// TestMeshSyncReadyTracksDeploymentRollout verifies a new MeshSync generation
// reports Ready=True only once the Deployment returned by Server-Side Apply has
// observed that generation and runs every desired replica on the new spec. The
// pod of the previous spec stays ready while the rollout starts, so the ready
// replica count alone cannot tell the two apart. Once the old pod is gone
// (maxSurge 0) and the new one is not ready yet, the health check runs first and
// reports HealthCheckFailed with a timed retry: from the Deployment status that
// state is the same as a pod that fails after a finished rollout.
func TestMeshSyncReadyTracksDeploymentRollout(t *testing.T) {
	for _, tc := range []struct {
		name           string
		observed       int64
		updated        int32
		staleCache     bool
		newPodStarting bool
		terminating    int32
		wantReady      bool
	}{
		{name: "stale Deployment generation", observed: 1, updated: 1},
		{name: "old pod still ready during rollout", observed: 2},
		{name: "cache still reports the previous rollout complete", observed: 1, updated: 1, staleCache: true},
		{name: "old pod gone, new pod not ready yet", observed: 2, updated: 1, newPodStarting: true},
		{name: "rollout complete", observed: 2, updated: 1, wantReady: true},
		{name: "old pod stuck terminating on an unreachable node", observed: 2, updated: 1, terminating: 1, wantReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := setupMeshSyncTestScheme(t)
			meshsync := &v1alpha1.MeshSync{
				ObjectMeta: metav1.ObjectMeta{Name: testSyncName, Namespace: testMesheryNamespace, UID: "meshsync-rollout-uid", Generation: 2},
				Spec: v1alpha1.MeshSyncSpec{
					Size: 1, Version: "1.0.3",
					Broker: v1alpha1.MeshsyncBroker{Custom: v1alpha1.CustomMeshsyncBroker{URL: testNatsURL}},
				},
				Status: v1alpha1.MeshSyncStatus{Conditions: []metav1.Condition{{
					Type: meshsyncReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1,
					Reason: testReadySuccessReason, Message: "meshsync reconciled successfully", LastTransitionTime: metav1.Now(),
				}}},
			}
			cached := meshsyncpackage.GetServerObject(meshsync, "").(*appsv1.Deployment)
			cached.Generation = 2
			cached.Status = appsv1.DeploymentStatus{
				ObservedGeneration: tc.observed, Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, UpdatedReplicas: tc.updated,
			}
			if tc.terminating > 0 {
				cached.Status.TerminatingReplicas = &tc.terminating
			}
			if tc.newPodStarting {
				cached.Status.ReadyReplicas, cached.Status.AvailableReplicas = 0, 0
			}
			applied := cached.DeepCopy()
			if tc.staleCache {
				// The cached object's previous rollout is internally complete,
				// but apply returns the newer generation from the API server.
				cached.Generation = 1
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(meshsync, &appsv1.Deployment{}).WithObjects(meshsync, cached).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if patch.Type() == types.ApplyPatchType {
						if workload, ok := obj.(*appsv1.Deployment); ok {
							applied.DeepCopyInto(workload)
						}
						return nil
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &MeshSyncReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
			result, err := r.performReconciliation(t.Context(), logr.Discard(), meshsync.DeepCopy())
			g.Expect(err).NotTo(HaveOccurred())
			current := &v1alpha1.MeshSync{}
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(meshsync), current)).To(Succeed())
			condition := meta.FindStatusCondition(current.Status.Conditions, meshsyncReadyCondition)
			g.Expect(condition).NotTo(BeNil())
			wantStatus, wantReason, wantRequeue := metav1.ConditionFalse, "RolloutInProgress", time.Duration(0)
			switch {
			case tc.wantReady:
				wantStatus, wantReason = metav1.ConditionTrue, testReadySuccessReason
			case tc.newPodStarting:
				wantReason, wantRequeue = healthCheckFailedReason, healthCheckRetryInterval
				g.Expect(condition.Message).To(ContainSubstring("0 of 1 replicas ready"))
			}
			g.Expect(condition.Status).To(Equal(wantStatus))
			g.Expect(condition.Reason).To(Equal(wantReason))
			g.Expect(result.RequeueAfter).To(Equal(wantRequeue))
			g.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
			g.Expect(current.Status.PublishingTo).To(Equal(testNatsURL), "the broker endpoint stays published during the rollout")
		})
	}
}
