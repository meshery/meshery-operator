/*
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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BrokerSpec defines the desired state of Broker.
// (Field order is optimised for struct alignment; the JSON/CRD shape is
// unaffected.)
type BrokerSpec struct {
	// Reloader overrides the NATS config-reloader sidecar image repository and
	// tag. When omitted the operator uses the pinned reloader image from its
	// vendored chart.
	// +optional
	Reloader *BrokerReloaderSpec `json:"reloader,omitempty" yaml:"reloader,omitempty"`

	// Repository overrides the default NATS image repository ("nats").
	// When combined with Version, the full image is "<repository>:<version>";
	// any embedded tag or digest in Repository is replaced by the explicit Version.
	// An air-gapped installation points this at a private registry.
	// +optional
	Repository string `json:"repository,omitempty" yaml:"repository,omitempty"`

	// Version pins the NATS server image tag. When empty the operator uses the
	// pinned NATS version from its vendored chart - never a moving channel tag.
	// Use the bare tag the registry publishes ("2.14.2-alpine"); a leading "v"
	// is stripped when the remainder parses as semver, because library/nats
	// publishes no v-prefixed image tags (non-semver tags like "vcustom" are
	// kept as-is). A moving tag ("latest") is honoured if you ask for one
	// explicitly, and is then pulled on every restart.
	// +optional
	Version string `json:"version,omitempty" yaml:"version,omitempty"`

	// Service controls how the broker is exposed on the network. Every field is
	// reconcilable in place: editing it updates the live Service and re-derives
	// status.endpoint without recreating the broker pods.
	// +optional
	Service BrokerServiceSpec `json:"service,omitempty" yaml:"service,omitempty"`

	// Size is the number of NATS server replicas.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=1
	Size int32 `json:"size,omitempty" yaml:"size,omitempty"`
}

// BrokerReloaderSpec configures the NATS config-reloader sidecar image.
type BrokerReloaderSpec struct {
	// Repository overrides the default NATS config-reloader image repository
	// ("natsio/nats-server-config-reloader"). When combined with Version, the
	// full image is "<repository>:<version>"; any embedded tag or digest in
	// Repository is replaced by the explicit Version.
	// An air-gapped installation points this at a private registry.
	// +optional
	Repository string `json:"repository,omitempty" yaml:"repository,omitempty"`

	// Version pins the NATS config-reloader image tag. When empty the operator
	// uses the pinned version from its vendored chart. A leading "v" is
	// stripped when the remainder parses as semver (non-semver tags like
	// "vcustom" are kept as-is); a moving tag ("latest") is honoured if
	// requested explicitly and sets the pull policy to Always.
	// +optional
	Version string `json:"version,omitempty" yaml:"version,omitempty"`
}

// BrokerServiceSpec configures the client-facing NATS Service.
//
// +kubebuilder:validation:XValidation:rule="!has(self.loadBalancerClass) || !has(self.type) || self.type == 'LoadBalancer'",message="loadBalancerClass is only valid when service type is LoadBalancer"
// +kubebuilder:validation:XValidation:rule="!has(self.loadBalancerSourceRanges) || !has(self.type) || self.type == 'LoadBalancer'",message="loadBalancerSourceRanges is only valid when service type is LoadBalancer"
type BrokerServiceSpec struct {
	// Annotations are merged onto the client Service (cloud LB hints, MetalLB
	// address pools, internal-LB switches).
	// +optional
	Annotations map[string]string `json:"annotations,omitempty" yaml:"annotations,omitempty"`

	// LoadBalancerClass selects a specific load-balancer implementation
	// (LoadBalancer type only).
	// +optional
	LoadBalancerClass *string `json:"loadBalancerClass,omitempty" yaml:"loadBalancerClass,omitempty"`

	// Type is the Kubernetes Service type for client access. When empty the
	// broker stays cluster-internal (ClusterIP). Set LoadBalancer to acquire a
	// cloud load-balancer address, or NodePort to expose the broker on node
	// IPs.
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +optional
	Type corev1.ServiceType `json:"type,omitempty" yaml:"type,omitempty"`

	// Implementation note (kept out of the generated API docs by the blank line
	// below): the endpoint is validated at admission so a malformed value - a scheme
	// prefix like nats://, a bare hostname without port, an invalid port, a path, or an
	// unrendered template placeholder - is rejected when the Broker is written,
	// instead of corrupting downstream endpoint consumers (Meshery Server) which
	// add the nats:// scheme themselves. The pattern is duplicated in the other
	// API version; TestExternalEndpointOverridePattern (api/v1alpha1) keeps the
	// generated copies identical and checks them against net.SplitHostPort.

	// ExternalEndpointOverride pins the advertised external endpoint (host:port)
	// when auto-derivation is undesirable: an ingress/gateway in front of the
	// broker, an air-gapped topology, or NAT. The nats:// scheme is added by
	// consumers. Must be in host:port format with a port between 1 and 65535;
	// IPv6 addresses must be bracketed ([2001:db8::1]:4222). Do not include a scheme.
	// +kubebuilder:validation:Pattern=`^((([a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?\.)*[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?\.?)|\[(([0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,7}:|([0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,5}(:[0-9a-fA-F]{1,4}){1,2}|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1,3}|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,4}|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,5}|[0-9a-fA-F]{1,4}:(:[0-9a-fA-F]{1,4}){1,6}|:((:[0-9a-fA-F]{1,4}){1,7}|:)|(([0-9a-fA-F]{1,4}:){6}|([0-9a-fA-F]{1,4}:){1,5}:|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1}:|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,2}:|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,3}:|[0-9a-fA-F]{1,4}:(:[0-9a-fA-F]{1,4}){1,4}:|::([0-9a-fA-F]{1,4}:){0,5})((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]))\]):0*([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`
	// +optional
	ExternalEndpointOverride string `json:"externalEndpointOverride,omitempty" yaml:"externalEndpointOverride,omitempty"`

	// Implementation note (kept out of the generated API docs by the blank line
	// below): entries are validated at admission so a malformed value - an
	// unrendered template placeholder, a bare IP, a hostname - is rejected when
	// the Broker is written, instead of surfacing as a perpetual reconcile error
	// once the operator applies the client Service. Kubernetes 1.31+ has CEL
	// isCIDR(), but older API servers reject any CRD that uses it, so this is an
	// OpenAPI pattern, which every Kubernetes version accepts. The pattern is
	// duplicated in the other API version; TestLoadBalancerSourceRangesPattern
	// (api/v1alpha1) keeps the generated copies identical and checks them
	// against net.ParseCIDR.

	// LoadBalancerSourceRanges restricts client access to the given CIDRs
	// (LoadBalancer type only). Each entry must be an IPv4 or IPv6 CIDR, such as
	// 203.0.113.0/24 or 2001:db8::/32.
	// +kubebuilder:validation:items:Pattern=`^(((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])/(3[0-2]|[12][0-9]|[0-9])|(([0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,7}:|([0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,5}(:[0-9a-fA-F]{1,4}){1,2}|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1,3}|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,4}|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,5}|[0-9a-fA-F]{1,4}:(:[0-9a-fA-F]{1,4}){1,6}|:((:[0-9a-fA-F]{1,4}){1,7}|:)|(([0-9a-fA-F]{1,4}:){6}|([0-9a-fA-F]{1,4}:){1,5}:|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1}:|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,2}:|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,3}:|[0-9a-fA-F]{1,4}:(:[0-9a-fA-F]{1,4}){1,4}:|::([0-9a-fA-F]{1,4}:){0,5})((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]))/(12[0-8]|1[01][0-9]|[1-9][0-9]|[0-9]))$`
	// +optional
	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty" yaml:"loadBalancerSourceRanges,omitempty"`
}

type Endpoint struct {
	Internal string `json:"internal,omitempty" yaml:"internal,omitempty"`
	External string `json:"external,omitempty" yaml:"external,omitempty"`
}

// BrokerConnectionSummary summarizes live NATS client connectivity across
// broker replicas.
type BrokerConnectionSummary struct {
	// TotalClients is the sum of active client connections (num_connections)
	// reported by reachable NATS replicas. This count is only authoritative
	// when Partial is false; when Partial is true (including when
	// ReachableReplicas is 0), consumers should treat the total as partial or
	// unavailable rather than an exact zero.
	TotalClients int32 `json:"totalClients" yaml:"totalClients"`

	// ReachableReplicas is the number of NATS replicas whose monitoring
	// endpoint responded.
	ReachableReplicas int32 `json:"reachableReplicas" yaml:"reachableReplicas"`

	// DesiredReplicas is the expected NATS replica count (spec.size).
	DesiredReplicas int32 `json:"desiredReplicas" yaml:"desiredReplicas"`

	// Partial is true whenever ReachableReplicas < DesiredReplicas (including 0),
	// indicating that at least one replica could not be reached and TotalClients
	// is incomplete or unavailable.
	// +optional
	Partial bool `json:"partial,omitempty" yaml:"partial,omitempty"`
}

// BrokerStatus defines the observed state of Broker
type BrokerStatus struct {
	Endpoint    Endpoint                 `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	Connections *BrokerConnectionSummary `json:"connections,omitempty" yaml:"connections,omitempty"`
	Conditions  []metav1.Condition       `json:"conditions,omitempty" yaml:"conditions,omitempty"`
}

// Broker is the Schema for the brokers API
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=br,categories=meshery
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.spec.size`
// +kubebuilder:printcolumn:name="External",type=string,JSONPath=`.status.endpoint.external`
// +kubebuilder:printcolumn:name="Internal",type=string,JSONPath=`.status.endpoint.internal`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:object:root=true
type Broker struct {
	metav1.TypeMeta   `json:",inline" yaml:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" yaml:"metadata,omitempty"`
	Status            BrokerStatus `json:"status,omitempty" yaml:"status,omitempty"`
	Spec              BrokerSpec   `json:"spec,omitempty" yaml:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// BrokerList contains a list of Broker
type BrokerList struct {
	metav1.TypeMeta `json:",inline" yaml:",inline"`
	metav1.ListMeta `json:"metadata,omitempty" yaml:"metadata,omitempty"`
	Items           []Broker `json:"items" yaml:"items"`
}

func init() {
	SchemeBuilder.Register(&Broker{}, &BrokerList{})
}
