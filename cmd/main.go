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
	"os"
	"strings"

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	mesheryv1alpha2 "github.com/meshery/meshery-operator/api/v1alpha2"
	"github.com/meshery/meshery-operator/controllers"
	meshsyncpackage "github.com/meshery/meshery-operator/pkg/meshsync"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// RBAC for the controller-runtime metrics authn/authz filter: it delegates
// bearer-token authentication and SubjectAccessReview authorization to the API
// server, so the operator's ServiceAccount must be allowed to create both.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// leaderElectionID is the name of the Lease used to coordinate leader
// election. It MUST be stable across all replicas and restarts; otherwise
// every manager would acquire its own uniquely-named lease and never contend,
// defeating leader election entirely.
const leaderElectionID = "meshery-operator-leader.meshery.io"

type managerConfig struct {
	metricsAddr          string
	probeAddr            string
	namespace            string
	enableLeaderElection bool
}

func bindManagerFlags(fs *flag.FlagSet, cfg *managerConfig) {
	fs.StringVar(&cfg.metricsAddr, "metrics-addr", ":8443", "The address the metric endpoint binds to (served over TLS with authn/authz).")
	fs.StringVar(&cfg.probeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	fs.StringVar(&cfg.namespace, "namespace", "", "The namespace used for leader election. Defaults to the in-cluster service account namespace.")
	fs.BoolVar(&cfg.enableLeaderElection, "enable-leader-election", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
}

// resolveLeaderElectionNamespace returns the namespace to pass to
// controller-runtime for leader election. An explicit --namespace flag value
// is trimmed and used as-is; otherwise an empty string is returned so
// controller-runtime detects the in-cluster pod namespace from
// /var/run/secrets/kubernetes.io/serviceaccount/namespace.
func resolveLeaderElectionNamespace(flagNamespace string) string {
	return strings.TrimSpace(flagNamespace)
}

func newManagerOptions(cfg managerConfig, leaderElectionNamespace string) ctrl.Options {
	return ctrl.Options{
		Scheme: scheme,
		Metrics: server.Options{
			BindAddress: cfg.metricsAddr,
			// Serve metrics over TLS (controller-runtime self-signs when no
			// CertDir is provided) and gate access behind the API server's
			// authn + SubjectAccessReview authz, replacing the retired
			// kube-rbac-proxy sidecar (WS-5).
			SecureServing:  true,
			FilterProvider: filters.WithAuthenticationAndAuthorization,
		},
		HealthProbeBindAddress: cfg.probeAddr,
		WebhookServer: webhook.NewServer(webhook.Options{
			Port: 9443,
		}),
		LeaderElection:          cfg.enableLeaderElection,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: leaderElectionNamespace,
	}
}

func init() {
	// +kubebuilder:scaffold:scheme
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(mesheryv1alpha1.AddToScheme(scheme))
	utilruntime.Must(mesheryv1alpha2.AddToScheme(scheme))
}

func main() {
	var cfg managerConfig
	bindManagerFlags(flag.CommandLine, &cfg)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{})))

	leaderElectionNamespace := resolveLeaderElectionNamespace(cfg.namespace)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), newManagerOptions(cfg, leaderElectionNamespace))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to initialize clientset")
		os.Exit(1)
	}

	// MeshSync runs under its own read-only ServiceAccount when the deployment
	// names one; unset keeps the legacy default so older charts, which do not
	// create that ServiceAccount, keep scheduling MeshSync pods.
	meshsyncServiceAccount, err := meshsyncpackage.ResolveServiceAccountName(os.Getenv(meshsyncpackage.ServiceAccountEnv))
	if err != nil {
		setupLog.Error(err, "invalid MeshSync ServiceAccount configuration", "env", meshsyncpackage.ServiceAccountEnv)
		os.Exit(1)
	}
	setupLog.Info("MeshSync pods run under ServiceAccount", "serviceAccountName", meshsyncServiceAccount, "env", meshsyncpackage.ServiceAccountEnv)

	mReconciler := &controllers.MeshSyncReconciler{
		KubeConfig:         mgr.GetConfig(),
		Client:             mgr.GetClient(),
		Clientset:          clientset,
		Log:                ctrl.Log.WithName("MeshSync"),
		Scheme:             mgr.GetScheme(),
		ServiceAccountName: meshsyncServiceAccount,
	}

	bReconciler := &controllers.BrokerReconciler{
		Recorder:   mgr.GetEventRecorderFor("meshery-operator-broker"),
		KubeConfig: mgr.GetConfig(),
		Client:     mgr.GetClient(),
		Clientset:  clientset,
		Log:        ctrl.Log.WithName("Broker"),
		Scheme:     mgr.GetScheme(),
	}

	if err = mReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MeshSync")
		os.Exit(1)
	}
	if err = bReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Broker")
		os.Exit(1)
	}

	// Register the conversion webhook for the v1alpha2 hub so the served
	// v1alpha1 CRs round-trip through the /convert endpoint. Gated by
	// ENABLE_WEBHOOKS so `make run` (no serving certs) can opt out; in-cluster it
	// is required because the CRDs declare conversion strategy Webhook.
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		certPath := "/tmp/k8s-webhook-server/serving-certs/tls.crt"
		keyPath := "/tmp/k8s-webhook-server/serving-certs/tls.key"
		_, certErr := os.Stat(certPath)
		_, keyErr := os.Stat(keyPath)
		if (certErr == nil && keyErr == nil) || os.Getenv("ENABLE_WEBHOOKS") == "true" {
			if err = ctrl.NewWebhookManagedBy(mgr).For(&mesheryv1alpha2.Broker{}).Complete(); err != nil {
				setupLog.Error(err, "unable to create webhook", "webhook", "Broker")
				os.Exit(1)
			}
			if err = ctrl.NewWebhookManagedBy(mgr).For(&mesheryv1alpha2.MeshSync{}).Complete(); err != nil {
				setupLog.Error(err, "unable to create webhook", "webhook", "MeshSync")
				os.Exit(1)
			}
		} else {
			setupLog.Info("Webhook serving certificate or key not found, skipping webhook registration. If webhooks are required, ensure certs are mounted or set ENABLE_WEBHOOKS=true to force.", "certPath", certPath, "keyPath", keyPath)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
