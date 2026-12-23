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
	"flag"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	enableLeaderElectionFlag = "--enable-leader-election"
	testCustomNamespace      = "custom-ns"
)

func TestResolveLeaderElectionNamespace(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		flagNamespace string
		want          string
	}{
		{
			name: "empty flag leaves namespace empty for in-cluster detection",
			want: "",
		},
		{
			name:          "whitespace-only flag leaves namespace empty",
			flagNamespace: " \t\n ",
			want:          "",
		},
		{
			name:          "explicit flag value is preserved",
			flagNamespace: testCustomNamespace,
			want:          testCustomNamespace,
		},
		{
			name:          "explicit flag trims surrounding whitespace",
			flagNamespace: " meshery-system ",
			want:          "meshery-system",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := resolveLeaderElectionNamespace(tc.flagNamespace)
			if got != tc.want {
				t.Fatalf("resolveLeaderElectionNamespace(%q) = %q, want %q", tc.flagNamespace, got, tc.want)
			}
		})
	}
}

func TestBindManagerFlagsAndOptions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		wantNamespace  string
		args           []string
		wantLeaderElec bool
	}{
		{
			name:           "manifest defaults do not pin meshery namespace",
			args:           []string{enableLeaderElectionFlag, "--metrics-addr=:8443", "--health-probe-bind-address=:8081"},
			wantNamespace:  "",
			wantLeaderElec: true,
		},
		{
			name:           "explicit --namespace flag sets LeaderElectionNamespace",
			args:           []string{enableLeaderElectionFlag, "--namespace=" + testCustomNamespace},
			wantNamespace:  testCustomNamespace,
			wantLeaderElec: true,
		},
		{
			name:           "whitespace-only --namespace flag normalizes to empty",
			args:           []string{enableLeaderElectionFlag, "--namespace=   "},
			wantNamespace:  "",
			wantLeaderElec: true,
		},
		{
			name:           "leader election disabled by default",
			args:           nil,
			wantNamespace:  "",
			wantLeaderElec: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var cfg managerConfig
			fs := flag.NewFlagSet("manager", flag.ContinueOnError)
			bindManagerFlags(fs, &cfg)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("fs.Parse(%v) returned unexpected error: %v", tc.args, err)
			}

			ns := resolveLeaderElectionNamespace(cfg.namespace)
			opts := newManagerOptions(cfg, ns, webhookServerOptions())

			if opts.LeaderElection != tc.wantLeaderElec {
				t.Errorf("LeaderElection = %v, want %v", opts.LeaderElection, tc.wantLeaderElec)
			}
			if opts.LeaderElectionID != leaderElectionID {
				t.Errorf("LeaderElectionID = %q, want %q", opts.LeaderElectionID, leaderElectionID)
			}
			if opts.LeaderElectionNamespace != tc.wantNamespace {
				t.Errorf("LeaderElectionNamespace = %q, want %q", opts.LeaderElectionNamespace, tc.wantNamespace)
			}
			if opts.Scheme != scheme {
				t.Errorf("Scheme was not wired to package scheme")
			}
			if !opts.Metrics.SecureServing {
				t.Errorf("Metrics.SecureServing = false, want true")
			}
			if opts.Metrics.BindAddress != ":8443" {
				t.Errorf("Metrics.BindAddress = %q, want %q", opts.Metrics.BindAddress, ":8443")
			}
			if opts.HealthProbeBindAddress != ":8081" {
				t.Errorf("HealthProbeBindAddress = %q, want %q", opts.HealthProbeBindAddress, ":8081")
			}
		})
	}
}

// TestNewManagerOptionsServesTheCheckedWebhookOptions pins the webhook server to
// the options main passes in, the ones resolveWebhookEnablement checked, so the
// server cannot load a certificate from a path the check did not inspect.
func TestNewManagerOptionsServesTheCheckedWebhookOptions(t *testing.T) {
	t.Parallel()

	checked := webhookServerOptions()
	checked.CertDir = t.TempDir()

	opts := newManagerOptions(managerConfig{}, "", checked)
	srv, ok := opts.WebhookServer.(*webhook.DefaultServer)
	if !ok {
		t.Fatalf("WebhookServer is %T, want *webhook.DefaultServer", opts.WebhookServer)
	}
	got := srv.Options
	if got.CertDir != checked.CertDir || got.CertName != checked.CertName ||
		got.KeyName != checked.KeyName || got.Port != checked.Port {
		t.Fatalf("webhook server options %s/{%s,%s}:%d, want the checked %s/{%s,%s}:%d",
			got.CertDir, got.CertName, got.KeyName, got.Port,
			checked.CertDir, checked.CertName, checked.KeyName, checked.Port)
	}
}
