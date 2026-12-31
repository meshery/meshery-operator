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
	"fmt"

	"github.com/meshery/meshery-operator/pkg/utils"
	meshkiterrors "github.com/meshery/meshkit/errors"
)

// Error codes. Codes are unique within this component; allocate the next free
// code from helpers/component_info.json and bump its next_error_code.
const (
	ErrGetMeshsyncCode              = "1001"
	ErrCreateMeshsyncCode           = "1002"
	ErrReconcileMeshsyncCode        = "1003"
	ErrGetBrokerCode                = "1004"
	ErrCreateBrokerCode             = "1005"
	ErrReconcileBrokerCode          = "1006"
	ErrReconcileCRCode              = "1007"
	ErrDeleteMeshsyncCode           = "1008"
	ErrDeleteBrokerCode             = "1009"
	ErrCheckHealthCode              = "1010"
	ErrGetEndpointCode              = "1011"
	ErrUpdateResourceCode           = "1012"
	ErrMarshalCode                  = "1017"
	ErrCleanupBrokerCode            = "1022"
	ErrAuthSecretMissingTokenCode   = "1025"
	ErrAuthSecretMirrorConflictCode = "1027"
)

// ErrGetMeshsync is returned when the MeshSync custom resource cannot be fetched.
func ErrGetMeshsync(err error) error {
	return meshkiterrors.New(ErrGetMeshsyncCode, meshkiterrors.Alert,
		[]string{"Unable to get the MeshSync resource"},
		[]string{utils.ErrorString(err)},
		[]string{"The MeshSync custom resource was deleted, or operator RBAC denies get/list/watch on meshsyncs"},
		[]string{"Confirm the MeshSync CR exists and that the operator's ClusterRole grants get/list/watch on meshsyncs.meshery.io"})
}

// ErrCreateMeshsync is returned when the MeshSync workload cannot be created.
func ErrCreateMeshsync(err error) error {
	return meshkiterrors.New(ErrCreateMeshsyncCode, meshkiterrors.Alert,
		[]string{"Unable to create the MeshSync workload"},
		[]string{utils.ErrorString(err)},
		[]string{"The MeshSync Deployment or its owned objects could not be created"},
		[]string{"Check the operator RBAC for deployments and inspect the events in the MeshSync namespace"})
}

// ErrDeleteMeshsync is returned when MeshSync-owned objects cannot be deleted.
func ErrDeleteMeshsync(err error) error {
	return meshkiterrors.New(ErrDeleteMeshsyncCode, meshkiterrors.Alert,
		[]string{"Unable to delete the MeshSync workload"},
		[]string{utils.ErrorString(err)},
		[]string{"Owned MeshSync objects could not be deleted during finalization"},
		[]string{"Inspect the MeshSync finalizers and confirm the operator RBAC grants delete on deployments"})
}

// ErrReconcileMeshsync is returned when MeshSync reconciliation fails.
func ErrReconcileMeshsync(err error) error {
	return meshkiterrors.New(ErrReconcileMeshsyncCode, meshkiterrors.Alert,
		[]string{"MeshSync reconciliation failed"},
		[]string{utils.ErrorString(err)},
		[]string{"Broker configuration, workload deployment, or the health check failed for MeshSync"},
		[]string{"Check the MeshSync status conditions and the operator logs for the failing reconcile step"})
}

// ErrGetBroker is returned when the Broker custom resource cannot be fetched.
func ErrGetBroker(err error) error {
	return meshkiterrors.New(ErrGetBrokerCode, meshkiterrors.Alert,
		[]string{"Unable to get the Broker resource"},
		[]string{utils.ErrorString(err)},
		[]string{"The Broker custom resource was deleted, or operator RBAC denies get/list/watch on brokers"},
		[]string{"Confirm the Broker CR exists and that the operator's ClusterRole grants get/list/watch on brokers.meshery.io"})
}

// ErrCreateBroker is returned when the Broker workload cannot be created.
func ErrCreateBroker(err error) error {
	return meshkiterrors.New(ErrCreateBrokerCode, meshkiterrors.Alert,
		[]string{"Unable to create the Broker workload"},
		[]string{utils.ErrorString(err)},
		[]string{"The NATS StatefulSet, Service, or ConfigMaps could not be created"},
		[]string{"Check the operator RBAC and inspect the events on the owned objects in the broker namespace"})
}

// ErrDeleteBroker is returned when Broker-owned objects cannot be deleted.
func ErrDeleteBroker(err error) error {
	return meshkiterrors.New(ErrDeleteBrokerCode, meshkiterrors.Alert,
		[]string{"Unable to delete the Broker workload"},
		[]string{utils.ErrorString(err)},
		[]string{"Owned broker objects could not be deleted during finalization"},
		[]string{"Inspect the Broker finalizers and confirm the operator RBAC grants delete on statefulsets, services, and configmaps"})
}

// ErrReconcileBroker is returned when Broker reconciliation fails.
func ErrReconcileBroker(err error) error {
	return meshkiterrors.New(ErrReconcileBrokerCode, meshkiterrors.Alert,
		[]string{"Broker reconciliation failed"},
		[]string{utils.ErrorString(err)},
		[]string{"The NATS StatefulSet, Service, or ConfigMaps could not be created or updated"},
		[]string{"Check the operator RBAC and inspect the events on the owned objects in the broker namespace"})
}

// ErrReconcileCR is returned when a custom resource reconcile step fails.
func ErrReconcileCR(err error) error {
	return meshkiterrors.New(ErrReconcileCRCode, meshkiterrors.Alert,
		[]string{"Custom resource reconciliation failed"},
		[]string{utils.ErrorString(err)},
		[]string{"A reconcile step failed for the custom resource"},
		[]string{"Check the operator logs for the underlying cause; the controller will requeue and retry"})
}

// ErrCheckHealth is returned when a managed workload fails its health check.
func ErrCheckHealth(err error) error {
	return meshkiterrors.New(ErrCheckHealthCode, meshkiterrors.Alert,
		[]string{"Workload health check failed"},
		[]string{utils.ErrorString(err)},
		[]string{"The StatefulSet or Deployment has not reached its desired ReadyReplicas"},
		[]string{"Inspect the pod status and events for the workload; the controller will requeue and retry"})
}

// ErrGetEndpoint is returned when the broker endpoint cannot be derived.
func ErrGetEndpoint(err error) error {
	return meshkiterrors.New(ErrGetEndpointCode, meshkiterrors.Alert,
		[]string{"Unable to derive the broker endpoint"},
		[]string{utils.ErrorString(err)},
		[]string{"The broker Service has no reachable internal or external address yet"},
		[]string{"Verify the broker Service exists and has assigned ports and an address; LoadBalancer addresses may still be pending"})
}

// ErrUpdateResource is returned when a resource or its status cannot be updated.
func ErrUpdateResource(err error) error {
	return meshkiterrors.New(ErrUpdateResourceCode, meshkiterrors.Alert,
		[]string{"Unable to update the resource"},
		[]string{utils.ErrorString(err)},
		[]string{"A status patch or resource update conflicted or was rejected by the API server"},
		[]string{"Check for concurrent writers and confirm the operator RBAC grants update on the resource and its status; the controller will retry"})
}

// ErrMarshal is returned when a resource cannot be marshaled for a status patch.
func ErrMarshal(err error) error {
	return meshkiterrors.New(ErrMarshalCode, meshkiterrors.Alert,
		[]string{"Unable to marshal the resource"},
		[]string{utils.ErrorString(err)},
		[]string{"The custom resource could not be serialized for a status patch"},
		[]string{"This indicates a defect in the status builder; please report it with the operator logs"})
}

// ErrCleanupBroker is returned when obsolete Broker children cannot be pruned.
func ErrCleanupBroker(namespace, name string, err error) error {
	return meshkiterrors.New(ErrCleanupBrokerCode, meshkiterrors.Alert,
		[]string{"Unable to clean up obsolete Broker resources"},
		[]string{fmt.Sprintf("Broker %s/%s: %s", namespace, name, utils.ErrorString(err))},
		[]string{"The operator could not inspect or delete obsolete broker workloads and services during an upgrade"},
		[]string{"Inspect the Broker Cleanup condition and operator logs, and confirm RBAC permits listing MeshSync deployments and deleting broker StatefulSets and Services"})
}

// ErrAuthSecretMissingToken is returned when the broker's authentication Secret has no token key.
func ErrAuthSecretMissingToken(namespace, name string) error {
	return meshkiterrors.New(ErrAuthSecretMissingTokenCode, meshkiterrors.Alert,
		[]string{"Broker authentication Secret does not contain a valid token"},
		[]string{fmt.Sprintf("Secret %s/%s contains an empty or missing auth token", namespace, name)},
		[]string{"The broker authentication Secret was created without a token, or the token has not been generated yet"},
		[]string{"Wait for the Broker controller to generate/repair the token, or recreate the meshery-nats-auth Secret with a valid token"})
}

// ErrAuthSecretMirrorConflict is returned when the mirrored broker auth Secret
// in the MeshSync namespace is controlled by another resource, so mirroring the
// cross-namespace token over it would overwrite that resource's credential.
func ErrAuthSecretMirrorConflict(namespace, name, ownerKind, ownerName string) error {
	return meshkiterrors.New(ErrAuthSecretMirrorConflictCode, meshkiterrors.Alert,
		[]string{"Unable to mirror the broker authentication Secret"},
		[]string{fmt.Sprintf("Secret %s/%s is controlled by %s/%s", namespace, name, ownerKind, ownerName)},
		[]string{"A local Broker or another MeshSync already owns the auth Secret in this namespace, with a token that may differ from the cross-namespace broker's"},
		[]string{"Point MeshSync at the local Broker, or remove the conflicting owner resource so its Secret is released before mirroring"})
}
