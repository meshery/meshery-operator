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
	"errors"
	"strings"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
)

const errBoom = "boom"

// assertMeshkitError verifies a constructor returns a MeshKit structured error
// carrying the expected code, Alert severity, and the underlying cause.
func assertMeshkitError(t *testing.T, err error, wantCode, wantCause string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if got := meshkiterrors.GetCode(err); got != wantCode {
		t.Errorf("expected code %q, got %q", wantCode, got)
	}
	if got := meshkiterrors.GetSeverity(err); got != meshkiterrors.Alert {
		t.Errorf("expected severity Alert (%d), got %d", meshkiterrors.Severity(meshkiterrors.Alert), got)
	}
	if wantCause != "" && !strings.Contains(err.Error(), wantCause) {
		t.Errorf("expected error to carry cause %q, got: %s", wantCause, err.Error())
	}
}

func TestErrGetMeshsync(t *testing.T) {
	assertMeshkitError(t, ErrGetMeshsync(errors.New(errBoom)), ErrGetMeshsyncCode, errBoom)
}

func TestErrCreateMeshsync(t *testing.T) {
	assertMeshkitError(t, ErrCreateMeshsync(errors.New(errBoom)), ErrCreateMeshsyncCode, errBoom)
}

func TestErrDeleteMeshsync(t *testing.T) {
	assertMeshkitError(t, ErrDeleteMeshsync(errors.New(errBoom)), ErrDeleteMeshsyncCode, errBoom)
}

func TestErrReconcileMeshsync(t *testing.T) {
	assertMeshkitError(t, ErrReconcileMeshsync(errors.New(errBoom)), ErrReconcileMeshsyncCode, errBoom)
}

func TestErrGetBroker(t *testing.T) {
	assertMeshkitError(t, ErrGetBroker(errors.New(errBoom)), ErrGetBrokerCode, errBoom)
}

func TestErrCreateBroker(t *testing.T) {
	assertMeshkitError(t, ErrCreateBroker(errors.New(errBoom)), ErrCreateBrokerCode, errBoom)
}

func TestErrDeleteBroker(t *testing.T) {
	assertMeshkitError(t, ErrDeleteBroker(errors.New(errBoom)), ErrDeleteBrokerCode, errBoom)
}

func TestErrReconcileBroker(t *testing.T) {
	assertMeshkitError(t, ErrReconcileBroker(errors.New(errBoom)), ErrReconcileBrokerCode, errBoom)
}

func TestErrReconcileCR(t *testing.T) {
	assertMeshkitError(t, ErrReconcileCR(errors.New(errBoom)), ErrReconcileCRCode, errBoom)
}

func TestErrCheckHealth(t *testing.T) {
	assertMeshkitError(t, ErrCheckHealth(errors.New(errBoom)), ErrCheckHealthCode, errBoom)
}

func TestErrGetEndpoint(t *testing.T) {
	assertMeshkitError(t, ErrGetEndpoint(errors.New(errBoom)), ErrGetEndpointCode, errBoom)
}

func TestErrUpdateResource(t *testing.T) {
	assertMeshkitError(t, ErrUpdateResource(errors.New(errBoom)), ErrUpdateResourceCode, errBoom)
}

func TestErrMarshal(t *testing.T) {
	assertMeshkitError(t, ErrMarshal(errors.New(errBoom)), ErrMarshalCode, errBoom)
}

// TestErrorCodesUnique guards against the historical code collision between the
// controllers registry and the pkg/* registries by asserting every code in this
// package is distinct.
func TestErrorCodesUnique(t *testing.T) {
	codes := []string{
		ErrGetMeshsyncCode, ErrCreateMeshsyncCode, ErrReconcileMeshsyncCode,
		ErrGetBrokerCode, ErrCreateBrokerCode, ErrReconcileBrokerCode,
		ErrReconcileCRCode, ErrDeleteMeshsyncCode, ErrDeleteBrokerCode,
		ErrCheckHealthCode, ErrGetEndpointCode, ErrUpdateResourceCode, ErrMarshalCode,
		ErrCleanupBrokerCode, ErrAuthSecretMissingTokenCode, ErrAuthSecretMirrorConflictCode,
	}
	seen := make(map[string]bool, len(codes))
	for _, c := range codes {
		if seen[c] {
			t.Errorf("duplicate error code %q within the controllers registry", c)
		}
		seen[c] = true
	}
}

func TestErrCleanupBroker(t *testing.T) {
	assertMeshkitError(t, ErrCleanupBroker("namespace", "broker", errors.New(errBoom)), ErrCleanupBrokerCode, "namespace/broker: "+errBoom)
}

func TestErrAuthSecretMissingToken(t *testing.T) {
	assertMeshkitError(t, ErrAuthSecretMissingToken("meshery", "meshery-nats-auth"), ErrAuthSecretMissingTokenCode, "meshery/meshery-nats-auth contains an empty or missing auth token")
}

func TestErrAuthSecretMirrorConflict(t *testing.T) {
	assertMeshkitError(t, ErrAuthSecretMirrorConflict("meshery", "meshery-nats-auth", "Broker", "meshery-broker"), ErrAuthSecretMirrorConflictCode, "Secret meshery/meshery-nats-auth is controlled by Broker/meshery-broker")
}

func TestErrConstructorsHandleNilError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
	}{
		{name: "ErrGetMeshsync", err: ErrGetMeshsync(nil), code: ErrGetMeshsyncCode},
		{name: "ErrCreateMeshsync", err: ErrCreateMeshsync(nil), code: ErrCreateMeshsyncCode},
		{name: "ErrDeleteMeshsync", err: ErrDeleteMeshsync(nil), code: ErrDeleteMeshsyncCode},
		{name: "ErrReconcileMeshsync", err: ErrReconcileMeshsync(nil), code: ErrReconcileMeshsyncCode},
		{name: "ErrGetBroker", err: ErrGetBroker(nil), code: ErrGetBrokerCode},
		{name: "ErrCreateBroker", err: ErrCreateBroker(nil), code: ErrCreateBrokerCode},
		{name: "ErrDeleteBroker", err: ErrDeleteBroker(nil), code: ErrDeleteBrokerCode},
		{name: "ErrReconcileBroker", err: ErrReconcileBroker(nil), code: ErrReconcileBrokerCode},
		{name: "ErrReconcileCR", err: ErrReconcileCR(nil), code: ErrReconcileCRCode},
		{name: "ErrCheckHealth", err: ErrCheckHealth(nil), code: ErrCheckHealthCode},
		{name: "ErrGetEndpoint", err: ErrGetEndpoint(nil), code: ErrGetEndpointCode},
		{name: "ErrUpdateResource", err: ErrUpdateResource(nil), code: ErrUpdateResourceCode},
		{name: "ErrMarshal", err: ErrMarshal(nil), code: ErrMarshalCode},
		{name: "ErrCleanupBroker", err: ErrCleanupBroker("namespace", "broker", nil), code: ErrCleanupBrokerCode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertMeshkitError(t, tc.err, tc.code, "")
		})
	}
}
