package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// SandboxGatewayNodeStatus is the state of the sandbox gateway on one node. It
// is cluster-scoped and named after the node, and has no spec. Its single
// writer, the gateway's node controller, creates the object and then updates
// the status subresource.
type SandboxGatewayNodeStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Status            *GatewayNodeStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type SandboxGatewayNodeStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxGatewayNodeStatus `json:"items"`
}

// GatewayNodeStatus is a snapshot, not an event log. False and zero are facts
// about the node, so every field except DecryptValidUntil is written.
type GatewayNodeStatus struct {
	Envoy          GatewayEnvoyStatus     `json:"envoy"`
	Processor      GatewayProcessorStatus `json:"processor"`
	NodeController GatewayComponentStatus `json:"nodeController"`
	Overloaded     bool                   `json:"overloaded"`
	Names          GatewayNameCounts      `json:"names"`
	// MintRateLimited counts names the global mint rate limit held back.
	MintRateLimited int64 `json:"mintRateLimited"`
	// RefusedOverCap counts names refused because the node's cap was reached.
	RefusedOverCap int64 `json:"refusedOverCap"`
	// DegradedDecisions counts decisions taken without a current policy.
	DegradedDecisions int64 `json:"degradedDecisions"`
	// DecryptValidUntil is the earliest expiry among the certificates the node decrypts with.
	DecryptValidUntil *metav1.Time `json:"decryptValidUntil,omitempty"`
	ObservedAt        metav1.Time  `json:"observedAt"`
	// Failures are the TLS and protocol failures seen per pod and host, at most MaxGatewayFailures. Older writers omit them.
	Failures []GatewayFailure `json:"failures,omitempty"`
	// FailuresDropped counts failures since start that Failures leaves out: evicted under the writer's caps or past the list's bound.
	FailuresDropped int64 `json:"failuresDropped"`
}

// MaxGatewayFailures bounds GatewayNodeStatus.Failures.
const MaxGatewayFailures = 64

// GatewayFailureKind names what failed. Readers must accept kinds they do not know.
type GatewayFailureKind string

const (
	// GatewayFailureHandshake is a downstream TLS handshake that failed, such as a client that does not trust the gateway's CA.
	GatewayFailureHandshake GatewayFailureKind = "handshake_failed"
	// GatewayFailureClosedWithoutRequest is a TLS connection the client closed before sending any bytes over it.
	GatewayFailureClosedWithoutRequest GatewayFailureKind = "closed_without_request"
	// GatewayFailureNotHTTP is a TLS connection whose decrypted bytes are not HTTP.
	GatewayFailureNotHTTP GatewayFailureKind = "not_http_over_tls"
	// GatewayFailureUpstreamTLS is a TLS connection to the destination that failed, such as one that wants a client certificate.
	GatewayFailureUpstreamTLS GatewayFailureKind = "upstream_tls_failed"
	// GatewayFailureRefusedName is a server name the gateway never gets a certificate for.
	GatewayFailureRefusedName GatewayFailureKind = "refused_name"
)

// GatewayFailure counts one kind of failure between one pod and one host.
type GatewayFailure struct {
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Host is the server name, or the destination address when there is none.
	Host      string             `json:"host"`
	Kind      GatewayFailureKind `json:"kind"`
	Count     int64              `json:"count"`
	FirstSeen metav1.Time        `json:"firstSeen"`
	LastSeen  metav1.Time        `json:"lastSeen"`
}

type GatewayEnvoyStatus struct {
	Up      bool   `json:"up"`
	Version string `json:"version,omitempty"`
}

// GatewayEvaluatorState says whether the processor has a rule evaluator.
// Without one it passes every request.
type GatewayEvaluatorState string

const (
	GatewayEvaluatorAvailable   GatewayEvaluatorState = "available"
	GatewayEvaluatorUnavailable GatewayEvaluatorState = "unavailable"
)

type GatewayProcessorStatus struct {
	Up        bool                  `json:"up"`
	Evaluator GatewayEvaluatorState `json:"evaluator"`
}

// GatewayComponentStatus says whether one gateway component is running.
type GatewayComponentStatus struct {
	Up bool `json:"up"`
}

// GatewayNameCounts counts certificate names: Cached are held now, Minted since start, Cap bounds Cached.
type GatewayNameCounts struct {
	Cached int64 `json:"cached"`
	Minted int64 `json:"minted"`
	Cap    int64 `json:"cap"`
}
