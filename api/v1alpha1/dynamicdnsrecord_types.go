/*
Copyright 2026.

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Resolver is one way to learn the public address over DNS: a query sent
// straight to a server that answers with the address the query came from.
type Resolver struct {
	// Name identifies the resolver in status, events and metrics.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Server is the DNS server to ask, as host or host:port (port 53 when
	// left out). Ask the provider's authoritative server, not a recursive
	// resolver: a recursive resolver answers with its own address.
	// +kubebuilder:validation:MinLength=1
	Server string `json:"server"`

	// Query is the name to look up, e.g. o-o.myaddr.l.google.com.
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`

	// Type is the record type to ask for. A answers with the address
	// itself; TXT answers with it as text.
	// +kubebuilder:validation:Enum=A;TXT
	Type string `json:"type"`

	// Class is the DNS class to ask in. CH is for whoami-style queries such
	// as Cloudflare's whoami.cloudflare.
	// +kubebuilder:validation:Enum=IN;CH
	// +kubebuilder:default=IN
	// +optional
	Class string `json:"class,omitempty"`
}

// ProviderSpecificProperty is passed through to the DNSEndpoint as-is,
// e.g. external-dns.alpha.kubernetes.io/cloudflare-proxied.
type ProviderSpecificProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// EndpointTemplate shapes the DNSEndpoint the operator writes.
type EndpointTemplate struct {
	// Labels for the DNSEndpoint, e.g. one an external-dns label filter
	// selects on.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations for the DNSEndpoint.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// ProviderSpecific properties for the endpoint, passed through as-is.
	// +optional
	ProviderSpecific []ProviderSpecificProperty `json:"providerSpecific,omitempty"`
}

// DynamicDNSRecordSpec defines the desired state of DynamicDNSRecord.
type DynamicDNSRecordSpec struct {
	// DNSName is the record to keep pointed at the public address.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	DNSName string `json:"dnsName"`

	// RecordTTL is the TTL of the record, in seconds.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=300
	// +optional
	RecordTTL int64 `json:"recordTTL,omitempty"`

	// Interval is how often to check the public address.
	// +kubebuilder:default="5m"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// Resolvers to ask for the public address. Left empty, the operator
	// asks Google, OpenDNS and Cloudflare at their authoritative servers.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Resolvers []Resolver `json:"resolvers,omitempty"`

	// Quorum is how many resolvers must agree before the record changes.
	// Defaults to a majority of the resolvers.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Quorum *int32 `json:"quorum,omitempty"`

	// AllowPrivateAddresses lets the record point at an address that isn't
	// a global unicast one (RFC 1918, CGNAT 100.64.0.0/10, loopback, ...).
	// Off by default: such an answer means something between here and the
	// internet is wrong, and publishing it would break the record.
	// +optional
	AllowPrivateAddresses bool `json:"allowPrivateAddresses,omitempty"`

	// Endpoint shapes the DNSEndpoint the operator writes.
	// +optional
	Endpoint EndpointTemplate `json:"endpoint,omitempty"`
}

// ResolverObservation is what one resolver answered at the last check.
type ResolverObservation struct {
	// Name of the resolver.
	Name string `json:"name"`
	// Address it answered with, if any.
	// +optional
	Address string `json:"address,omitempty"`
	// Error, if it didn't answer with an address.
	// +optional
	Error string `json:"error,omitempty"`
}

// DynamicDNSRecordStatus defines the observed state of DynamicDNSRecord.
type DynamicDNSRecordStatus struct {
	// Address is the public address the record points at.
	// +optional
	Address string `json:"address,omitempty"`

	// LastChangeTime is when Address last changed.
	// +optional
	LastChangeTime *metav1.Time `json:"lastChangeTime,omitempty"`

	// LastCheckTime is when the resolvers were last asked.
	// +optional
	LastCheckTime *metav1.Time `json:"lastCheckTime,omitempty"`

	// Resolvers holds what each resolver answered at the last check.
	// +listType=map
	// +listMapKey=name
	// +optional
	Resolvers []ResolverObservation `json:"resolvers,omitempty"`

	// Endpoint is the name of the DNSEndpoint the operator writes.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// ObservedGeneration is the generation last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions: Ready is True when the resolvers reached quorum and the
	// DNSEndpoint holds their answer.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ddns,categories=dns
// +kubebuilder:printcolumn:name="DNS Name",type=string,JSONPath=`.spec.dnsName`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Changed",type=date,JSONPath=`.status.lastChangeTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// DynamicDNSRecord keeps a DNS record pointed at the cluster's public
// address. The operator learns the address over DNS and writes it into an
// external-dns DNSEndpoint of the same name, which external-dns publishes.
type DynamicDNSRecord struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of DynamicDNSRecord
	// +required
	Spec DynamicDNSRecordSpec `json:"spec"`

	// status defines the observed state of DynamicDNSRecord
	// +optional
	Status DynamicDNSRecordStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DynamicDNSRecordList contains a list of DynamicDNSRecord
type DynamicDNSRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DynamicDNSRecord `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DynamicDNSRecord{}, &DynamicDNSRecordList{})
}
