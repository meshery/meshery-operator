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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestDeriveEndpoint exercises the pure, non-blocking endpoint derivation across
// every Service type. It performs no network or apiserver I/O.
func TestDeriveEndpoint(t *testing.T) {
	const apiServerURL = "https://10.20.30.40:6443"
	const clusterIPInternal = "10.96.0.10:4222"
	const monitorPortName = "monitor"

	svc := func(typ corev1.ServiceType, clusterIP string, ports []corev1.ServicePort, ingress ...corev1.LoadBalancerIngress) *corev1.Service {
		s := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "meshery-nats", Namespace: "meshery"},
			Spec:       corev1.ServiceSpec{Type: typ, ClusterIP: clusterIP, Ports: ports},
		}
		s.Status.LoadBalancer.Ingress = ingress
		return s
	}
	clientPort := []corev1.ServicePort{
		{Name: clientPortName, Port: 4222, NodePort: 30422},
		{Name: monitorPortName, Port: 8222},
	}

	cases := []struct {
		name         string
		svc          *corev1.Service
		wantInternal string
		wantExternal string
		wantPending  bool
	}{
		{
			name:         "ClusterIP exposes internal only",
			svc:          svc(corev1.ServiceTypeClusterIP, "10.96.0.10", clientPort),
			wantInternal: clusterIPInternal,
			wantExternal: "",
		},
		{
			name:         "NodePort uses the API server host and node port",
			svc:          svc(corev1.ServiceTypeNodePort, "10.96.0.10", clientPort),
			wantInternal: clusterIPInternal,
			wantExternal: "10.20.30.40:30422",
		},
		{
			name:         "LoadBalancer with an ingress IP",
			svc:          svc(corev1.ServiceTypeLoadBalancer, "10.96.0.10", clientPort, corev1.LoadBalancerIngress{IP: "203.0.113.7"}),
			wantInternal: clusterIPInternal,
			wantExternal: "203.0.113.7:4222",
		},
		{
			name:         "LoadBalancer with an ingress hostname",
			svc:          svc(corev1.ServiceTypeLoadBalancer, "10.96.0.10", clientPort, corev1.LoadBalancerIngress{Hostname: "nats.lb.example.com"}),
			wantInternal: clusterIPInternal,
			wantExternal: "nats.lb.example.com:4222",
		},
		{
			name:         "LoadBalancer pending ingress",
			svc:          svc(corev1.ServiceTypeLoadBalancer, "10.96.0.10", clientPort),
			wantInternal: clusterIPInternal,
			wantExternal: "",
			wantPending:  true,
		},
		{
			name:         "headless service falls back to cluster DNS",
			svc:          svc(corev1.ServiceTypeClusterIP, corev1.ClusterIPNone, clientPort),
			wantInternal: "meshery-nats.meshery.svc.cluster.local:4222",
			wantExternal: "",
		},
		{
			name:         "missing client port falls back to the first port",
			svc:          svc(corev1.ServiceTypeClusterIP, "10.96.0.10", []corev1.ServicePort{{Name: monitorPortName, Port: 8222}}),
			wantInternal: "10.96.0.10:8222",
			wantExternal: "",
		},
		{
			name:         "no ports yields empty endpoints",
			svc:          svc(corev1.ServiceTypeClusterIP, "10.96.0.10", nil),
			wantInternal: "",
			wantExternal: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			internal, external, pending := DeriveEndpoint(tc.svc, apiServerURL)
			if internal != tc.wantInternal {
				t.Errorf("internal = %q, want %q", internal, tc.wantInternal)
			}
			if external != tc.wantExternal {
				t.Errorf("external = %q, want %q", external, tc.wantExternal)
			}
			if pending != tc.wantPending {
				t.Errorf("pending = %v, want %v", pending, tc.wantPending)
			}
		})
	}
}

func TestDefaultConnzQuerier(t *testing.T) {
	t.Run("uses a one-connection page while preserving total", func(t *testing.T) {
		u, err := url.Parse(ReplicaConnzURL(mesheryName, 0))
		if err != nil {
			t.Fatalf("parse replica connz URL: %v", err)
		}

		var gotRequestURI string
		largeConnections := strings.Repeat(`{"cid":"`+strings.Repeat("x", 2048)+`"},`, 1024)
		largeResponse := `{"total":1500,"num_connections":1024,"connections":[` + largeConnections + `{"cid":"last"}]}`
		if len(largeResponse) <= maxConnzResponseBytes {
			t.Fatalf("test fixture size = %d, want more than %d", len(largeResponse), maxConnzResponseBytes)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRequestURI = r.RequestURI
			if r.URL.Query().Get("limit") != "1" {
				_, _ = w.Write([]byte(largeResponse))
				return
			}
			_, _ = w.Write([]byte(`{"total":1500,"num_connections":1,"connections":[{"cid":"one"}]}`))
		}))

		got, err := DefaultConnzQuerier(srv.Client())(context.Background(), srv.URL+u.RequestURI())
		srv.Close()
		if err != nil {
			t.Fatalf("query ReplicaConnzURL response: %v", err)
		}
		if got != 1500 {
			t.Errorf("got %d, want total 1500", got)
		}
		if gotRequestURI != u.RequestURI() {
			t.Errorf("request URI = %q, want %q", gotRequestURI, u.RequestURI())
		}
	})

	t.Run("prefers total over paginated num_connections", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"total": 1500, "num_connections": 1024}`))
		}))
		defer srv.Close()

		got, err := DefaultConnzQuerier(srv.Client())(context.Background(), srv.URL)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != 1500 {
			t.Fatalf("got %d, want 1500", got)
		}
	})

	t.Run("falls back to num_connections when total is omitted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"num_connections": 7}`))
		}))
		defer srv.Close()

		got, err := DefaultConnzQuerier(srv.Client())(context.Background(), srv.URL)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != 7 {
			t.Fatalf("got %d, want 7", got)
		}
	})

	t.Run("rejects missing total and num_connections", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		if _, err := DefaultConnzQuerier(srv.Client())(context.Background(), srv.URL); err == nil {
			t.Fatal("expected error when both total and num_connections are missing")
		}
	})

	t.Run("non-200 status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		if _, err := DefaultConnzQuerier(srv.Client())(context.Background(), srv.URL); err == nil {
			t.Fatal("expected error for non-200 status")
		}
	})

	t.Run("invalid JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{invalid`))
		}))
		defer srv.Close()

		if _, err := DefaultConnzQuerier(srv.Client())(context.Background(), srv.URL); err == nil {
			t.Fatal("expected error for invalid JSON")
		}
	})
}

func TestReplicaConnzURL(t *testing.T) {
	u, err := url.Parse(ReplicaConnzURL(mesheryName, 0))
	if err != nil {
		t.Fatalf("parse replica connz URL: %v", err)
	}
	if u.Path != "/connz" {
		t.Errorf("path = %q, want %q", u.Path, "/connz")
	}
	if got := u.Query().Get("limit"); got != "1" {
		t.Errorf("limit = %q, want %q", got, "1")
	}
}

func TestCollectConnections(t *testing.T) {
	cases := []struct {
		querier         ConnzQuerier
		name            string
		want            mesheryv1alpha1.BrokerConnectionSummary
		desiredReplicas int32
	}{
		{
			name:            "single replica reachable",
			desiredReplicas: 1,
			querier: func(_ context.Context, url string) (int32, error) {
				if url != ReplicaConnzURL(mesheryName, 0) {
					t.Errorf("unexpected URL: %s", url)
				}
				return 4, nil
			},
			want: mesheryv1alpha1.BrokerConnectionSummary{
				TotalClients:      4,
				ReachableReplicas: 1,
				DesiredReplicas:   1,
				Partial:           false,
			},
		},
		{
			name:            "clustered all reachable",
			desiredReplicas: 3,
			querier: func(_ context.Context, url string) (int32, error) {
				switch {
				case strings.Contains(url, "-0."):
					return 2, nil
				case strings.Contains(url, "-1."):
					return 3, nil
				default:
					return 1, nil
				}
			},
			want: mesheryv1alpha1.BrokerConnectionSummary{
				TotalClients:      6,
				ReachableReplicas: 3,
				DesiredReplicas:   3,
				Partial:           false,
			},
		},
		{
			name:            "clustered partial failure",
			desiredReplicas: 3,
			querier: func(_ context.Context, url string) (int32, error) {
				if strings.Contains(url, "-1.") {
					return 0, ErrBrokerConnzQuery("timeout")
				}
				return 2, nil
			},
			want: mesheryv1alpha1.BrokerConnectionSummary{
				TotalClients:      4,
				ReachableReplicas: 2,
				DesiredReplicas:   3,
				Partial:           true,
			},
		},
		{
			name:            "total failure marks partial true",
			desiredReplicas: 2,
			querier: func(_ context.Context, _ string) (int32, error) {
				return 0, ErrBrokerConnzQuery("connection refused")
			},
			want: mesheryv1alpha1.BrokerConnectionSummary{
				TotalClients:      0,
				ReachableReplicas: 0,
				DesiredReplicas:   2,
				Partial:           true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CollectConnections(context.Background(), mesheryName, tc.desiredReplicas, tc.querier)
			if !ConnectionSummariesEqual(got, &tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestGetEndpointNilGuard(t *testing.T) {
	fakeClient := fake.NewClientBuilder().Build()
	cases := []struct {
		client client.Client
		broker *mesheryv1alpha1.Broker
		name   string
	}{
		{
			name:   "both broker and client nil",
			broker: nil,
			client: nil,
		},
		{
			name:   "nil broker with non-nil client",
			broker: nil,
			client: fakeClient,
		},
		{
			name:   "non-nil broker with nil client",
			broker: &mesheryv1alpha1.Broker{},
			client: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := GetEndpoint(context.Background(), tc.broker, tc.client, ""); err == nil {
				t.Fatalf("GetEndpoint(%v, %v) = nil, want error", tc.broker, tc.client)
			}
		})
	}
}
