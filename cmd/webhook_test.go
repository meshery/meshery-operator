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

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// certState is what a test materialises in the webhook certificate directory.
type certState string

const (
	certNone      certState = "no cert, no key"
	certBoth      certState = "cert and key"
	certOnly      certState = "cert without key"
	keyOnly       certState = "key without cert"
	certPathIsDir certState = "cert path is a directory"
	// The cert path leads to a device: it stands for any path that is neither a
	// regular file nor a directory, such as a pipe.
	certNotRegular certState = "cert path is a device"
	certEmpty      certState = "empty cert with key"
	keyEmpty       certState = "cert with empty key"
	// The files exist and are not empty, but the manager's user may not read the cert.
	certNoRead certState = "unreadable cert with key"
)

// makeUnreadable takes every permission off the file at path. It skips the test
// where that does not stop this user from reading the file: root, and file
// systems without permission bits.
func makeUnreadable(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("removing read permission from %s: %v", path, err)
	}
	if f, err := os.Open(filepath.Clean(path)); err == nil {
		_ = f.Close()
		t.Skip("this user can read a file with mode 0000, so the state cannot be built here")
	}
}

// optionsWithCerts returns the production webhook options re-pointed at a fresh
// temporary directory populated per state. Only CertDir is overridden, so the
// file names under test are the ones the manager uses.
func optionsWithCerts(t *testing.T, state certState) webhook.Options {
	t.Helper()
	opts := webhookServerOptions()
	opts.CertDir = t.TempDir()

	writeContent := func(name string, content []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(opts.CertDir, name), content, 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	write := func(name string) {
		t.Helper()
		writeContent(name, []byte("test"))
	}
	// A zero-byte file, as a Secret that is not fully synced leaves behind.
	writeEmpty := func(name string) {
		t.Helper()
		writeContent(name, nil)
	}
	switch state {
	case certNone:
	case certBoth:
		write(opts.CertName)
		write(opts.KeyName)
	case certOnly:
		write(opts.CertName)
	case keyOnly:
		write(opts.KeyName)
	case certPathIsDir:
		if err := os.Mkdir(filepath.Join(opts.CertDir, opts.CertName), 0o700); err != nil {
			t.Fatalf("creating directory at cert path: %v", err)
		}
		write(opts.KeyName)
	case certNotRegular:
		if err := os.Symlink(os.DevNull, filepath.Join(opts.CertDir, opts.CertName)); err != nil {
			t.Skipf("cannot link the cert path to %s: %v", os.DevNull, err)
		}
		write(opts.KeyName)
	case certEmpty:
		writeEmpty(opts.CertName)
		write(opts.KeyName)
	case keyEmpty:
		write(opts.CertName)
		writeEmpty(opts.KeyName)
	case certNoRead:
		write(opts.CertName)
		write(opts.KeyName)
		makeUnreadable(t, filepath.Join(opts.CertDir, opts.CertName))
	default:
		t.Fatalf("unknown cert state %q", state)
	}
	return opts
}

func TestResolveWebhookEnablement(t *testing.T) {
	allStates := []certState{certNone, certBoth, certOnly, keyOnly, certPathIsDir, certNotRegular, certEmpty, keyEmpty, certNoRead}

	// want describes one outcome: either an enablement or a MeshKit error code.
	type want struct {
		errCode string
		enabled bool
		warn    bool
	}
	enabled := want{enabled: true}
	disabled := want{enabled: false}
	// Off only because no certificate is mounted: the caller logs a warning.
	disabledWarn := want{enabled: false, warn: true}
	fails := func(code string) want { return want{errCode: code} }

	cases := []struct {
		outcomes map[certState]want
		env      string
	}{
		// Unset: the old-chart case (meshery/meshery#22555). Serve only when the
		// certificate is fully mounted; run without webhooks when it is absent.
		{env: "", outcomes: map[certState]want{
			certNone:       disabledWarn,
			certBoth:       enabled,
			certOnly:       fails(ErrWebhookServingCertIncompleteCode),
			keyOnly:        fails(ErrWebhookServingCertIncompleteCode),
			certPathIsDir:  fails(ErrWebhookServingCertUnreadableCode),
			certNotRegular: fails(ErrWebhookServingCertUnreadableCode),
			// Serving an empty or unreadable file would fail later, inside mgr.Start.
			certEmpty:  fails(ErrWebhookServingCertUnreadableCode),
			keyEmpty:   fails(ErrWebhookServingCertUnreadableCode),
			certNoRead: fails(ErrWebhookServingCertUnreadableCode),
		}},
		// Whitespace-only is treated as unset, not as an invalid value.
		{env: "  ", outcomes: map[certState]want{
			certNone: disabledWarn,
			certBoth: enabled,
		}},
		// Explicit true: a missing certificate is a misconfiguration.
		{env: "true", outcomes: map[certState]want{
			certNone:       fails(ErrWebhookServingCertMissingCode),
			certBoth:       enabled,
			certOnly:       fails(ErrWebhookServingCertMissingCode),
			keyOnly:        fails(ErrWebhookServingCertMissingCode),
			certPathIsDir:  fails(ErrWebhookServingCertUnreadableCode),
			certNotRegular: fails(ErrWebhookServingCertUnreadableCode),
			certEmpty:      fails(ErrWebhookServingCertUnreadableCode),
			keyEmpty:       fails(ErrWebhookServingCertUnreadableCode),
			certNoRead:     fails(ErrWebhookServingCertUnreadableCode),
		}},
		// The Helm chart quotes a bool; accept every ParseBool spelling.
		{env: "TRUE", outcomes: map[certState]want{
			certNone: fails(ErrWebhookServingCertMissingCode),
			certBoth: enabled,
		}},
		{env: " 1 ", outcomes: map[certState]want{
			certNone: fails(ErrWebhookServingCertMissingCode),
			certBoth: enabled,
		}},
		// Explicit false: never serve, and never inspect the certificate.
		{env: "false", outcomes: map[certState]want{
			certNone:       disabled,
			certBoth:       disabled,
			certOnly:       disabled,
			keyOnly:        disabled,
			certPathIsDir:  disabled,
			certNotRegular: disabled,
			certEmpty:      disabled,
			keyEmpty:       disabled,
			certNoRead:     disabled,
		}},
		{env: "False", outcomes: map[certState]want{
			certNone: disabled,
			certBoth: disabled,
		}},
		{env: "0", outcomes: map[certState]want{
			certBoth: disabled,
		}},
		// Anything else is refused rather than guessed at.
		{env: "yes", outcomes: map[certState]want{
			certNone: fails(ErrInvalidEnableWebhooksCode),
			certBoth: fails(ErrInvalidEnableWebhooksCode),
		}},
		{env: "enabled", outcomes: map[certState]want{
			certNone: fails(ErrInvalidEnableWebhooksCode),
			certBoth: fails(ErrInvalidEnableWebhooksCode),
		}},
	}

	// Unset, true and false are the contract's three modes: each must state an
	// outcome for every certificate state, so a new state cannot slip in untested.
	exhaustive := map[string]bool{"": true, "true": true, "false": true}

	for _, tc := range cases {
		for _, state := range allStates {
			w, ok := tc.outcomes[state]
			if !ok {
				if exhaustive[tc.env] {
					t.Errorf("ENABLE_WEBHOOKS=%q has no expected outcome for %q", tc.env, state)
				}
				continue
			}
			t.Run("ENABLE_WEBHOOKS="+tc.env+"/"+string(state), func(t *testing.T) {
				opts := optionsWithCerts(t, state)
				got, err := resolveWebhookEnablement(tc.env, opts)

				if w.errCode != "" {
					if err == nil {
						t.Fatalf("want error code %s, got enablement %+v", w.errCode, got)
					}
					if code := meshkiterrors.GetCode(err); code != w.errCode {
						t.Fatalf("want error code %s, got %s (%v)", w.errCode, code, err)
					}
					if got != (webhookEnablement{}) {
						t.Fatalf("want zero enablement alongside an error, got %+v", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got.Enabled != w.enabled {
					t.Fatalf("want Enabled=%t, got %+v", w.enabled, got)
				}
				if got.Warn != w.warn {
					t.Fatalf("want Warn=%t, got %+v", w.warn, got)
				}
				if got.Reason == "" {
					t.Fatal("want a Reason for the startup log, got none")
				}
			})
		}
	}
}

// TestWebhookServerOptionsMatchControllerRuntimeDefaults pins the certificate
// location stated in webhookServerOptions to controller-runtime's own defaults,
// which is where every manifest mounts the serving certificate. Registering a
// handler is the public trigger for the server's defaulting.
func TestWebhookServerOptionsMatchControllerRuntimeDefaults(t *testing.T) {
	srv, ok := webhook.NewServer(webhook.Options{}).(*webhook.DefaultServer)
	if !ok {
		t.Fatal("webhook.NewServer no longer returns *webhook.DefaultServer; re-derive the default comparison")
	}
	srv.Register("/defaulting-probe", http.NotFoundHandler())

	ours := webhookServerOptions()
	defaults := srv.Options
	if ours.CertDir != defaults.CertDir || ours.CertName != defaults.CertName || ours.KeyName != defaults.KeyName {
		t.Fatalf("webhookServerOptions certificate location %s/{%s,%s} differs from controller-runtime's default %s/{%s,%s}",
			ours.CertDir, ours.CertName, ours.KeyName, defaults.CertDir, defaults.CertName, defaults.KeyName)
	}
	if ours.Port != defaults.Port {
		t.Fatalf("webhookServerOptions port %d differs from controller-runtime's default %d", ours.Port, defaults.Port)
	}
}
