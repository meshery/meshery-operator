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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	mesheryv1alpha1 "github.com/meshery/meshery-operator/api/v1alpha1"
)

const (
	monitorPort            = 8222
	connzPath              = "/connz?limit=1" // NATS limit=0 resets to 1024; one entry keeps the bounded response small.
	connzPerRequestTimeout = 2 * time.Second
	connzPollTimeout       = 3 * time.Second
	maxConnzResponseBytes  = 1 << 20
)

// ConnzQuerier fetches the active client count from a single NATS monitoring
// /connz endpoint.
type ConnzQuerier func(ctx context.Context, url string) (int32, error)

type connzPayload struct {
	Total          *int32 `json:"total"`
	NumConnections *int32 `json:"num_connections"`
}

type replicaConnzResult struct {
	err     error
	clients int32
}

// ReplicaConnzURL returns the headless-Service /connz monitoring URL for the
// given StatefulSet pod ordinal in namespace.
func ReplicaConnzURL(namespace string, ordinal int32) string {
	return fmt.Sprintf("http://%s-%d.%s.%s.svc.cluster.local:%d%s",
		NATSServiceName, ordinal, natsHeadlessServiceName, namespace, monitorPort, connzPath)
}

// DefaultConnzQuerier queries NATS /connz over HTTP with a bounded per-request
// timeout, redirect disabled, and response size limit.
func DefaultConnzQuerier(httpClient *http.Client) ConnzQuerier {
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: connzPerRequestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return func(ctx context.Context, url string) (int32, error) {
		reqCtx, cancel := context.WithTimeout(ctx, connzPerRequestTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
		if err != nil {
			return 0, ErrBrokerConnzQuery(err.Error())
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, ErrBrokerConnzQuery(err.Error())
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			return 0, ErrBrokerConnzQuery(fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode))
		}

		var payload connzPayload
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxConnzResponseBytes)).Decode(&payload); err != nil {
			return 0, ErrBrokerConnzQuery(err.Error())
		}
		var count int32
		switch {
		case payload.Total != nil:
			count = *payload.Total
		case payload.NumConnections != nil:
			count = *payload.NumConnections
		default:
			return 0, ErrBrokerConnzQuery("missing total and num_connections in /connz response")
		}
		if count < 0 {
			return 0, ErrBrokerConnzQuery(fmt.Sprintf("negative client count: %d", count))
		}
		return count, nil
	}
}

// CollectConnections queries each NATS replica's /connz endpoint concurrently
// and returns an aggregate BrokerConnectionSummary. Partial is true whenever
// ReachableReplicas < DesiredReplicas (including 0).
func CollectConnections(ctx context.Context, namespace string, desiredReplicas int32, querier ConnzQuerier) *mesheryv1alpha1.BrokerConnectionSummary {
	if desiredReplicas < 1 {
		desiredReplicas = 1
	}
	if querier == nil {
		querier = DefaultConnzQuerier(nil)
	}

	pollCtx, cancel := context.WithTimeout(ctx, connzPollTimeout)
	defer cancel()

	results := make([]replicaConnzResult, desiredReplicas)
	var wg sync.WaitGroup
	for i := int32(0); i < desiredReplicas; i++ {
		wg.Add(1)
		go func(idx int32) {
			defer wg.Done()
			clients, err := querier(pollCtx, ReplicaConnzURL(namespace, idx))
			results[idx] = replicaConnzResult{clients: clients, err: err}
		}(i)
	}
	wg.Wait()

	var totalClients, reachable int32
	for _, res := range results {
		if res.err == nil {
			reachable++
			totalClients += res.clients
		}
	}

	return &mesheryv1alpha1.BrokerConnectionSummary{
		TotalClients:      totalClients,
		ReachableReplicas: reachable,
		DesiredReplicas:   desiredReplicas,
		Partial:           reachable < desiredReplicas,
	}
}

// ConnectionSummariesEqual reports whether two BrokerConnectionSummary values
// are field-identical.
func ConnectionSummariesEqual(a, b *mesheryv1alpha1.BrokerConnectionSummary) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.TotalClients == b.TotalClients &&
		a.ReachableReplicas == b.ReachableReplicas &&
		a.DesiredReplicas == b.DesiredReplicas &&
		a.Partial == b.Partial
}
