package v1alpha1

import (
	"crypto/sha256"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Status limits bound a single node snapshot rather than the number of nodes
// or rules a policy can target. Writers must report full Counts and set Truncated
// when details are omitted; long identifiers cannot be silently shortened.
const (
	MaxStatusRuleDetails        = 64
	MaxStatusConditions         = 8
	MaxRuleNameLength           = 256
	MaxStatusConditionKeyLength = 128
	MaxStatusDiagnosticLength   = 512
	MaxStatusErrorLength        = 2048
	MaxReferenceNameLength      = 253
	MaxReferenceUIDLength       = 128
	MaxStatusPodNames           = 64
	// A needRestart entry is "<namespace>/<pod>": a ClusterSandboxPolicy report
	// covers pods of many namespaces, so a bare pod name would collide.
	MaxNamespaceLength = 63
	MaxPodNameLength   = 253
	MaxPodRefLength    = MaxNamespaceLength + 1 + MaxPodNameLength
	// MaxStatusBypassPods bounds HTTPNodeStatus.Bypass.
	MaxStatusBypassPods = 64
	// MaxBypassNamesOffLength bounds HTTPPodBypass.NamesOff.
	MaxBypassNamesOffLength = 128
	// MaxStatusFailOpenWindows bounds HTTPNodeStatus.FailOpenWindows. The CRD schema uses it as maxItems.
	MaxStatusFailOpenWindows = 8
)

// HTTPGate is the effect of the node's gateway health gate on the pods a
// policy selects on this node.
type HTTPGate string

const (
	HTTPGateRedirecting   HTTPGate = "redirecting"
	HTTPGateFailingOpen   HTTPGate = "failing_open"
	HTTPGateFailingClosed HTTPGate = "failing_closed"
	HTTPGateNotBound      HTTPGate = "not_bound"
)

// HTTPNodeStatus reports how a policy's http section is applied on one node.
// NeedRestart holds at most MaxStatusPodNames entries of the form
// "<namespace>/<pod>"; a writer that drops
// names sets NodeStatus.Truncated.
type HTTPNodeStatus struct {
	BoundPods              int64    `json:"boundPods"`
	PreAttachBypass        int64    `json:"preAttachBypass"`
	NeedRestart            []string `json:"needRestart,omitempty"`
	Gate                   HTTPGate `json:"gate"`
	NodeControllerDegraded bool     `json:"nodeControllerDegraded"`
	// Bypass are the bound pods with a bypass annotation, at most MaxStatusBypassPods, sorted by namespace and pod. Older writers omit it.
	Bypass []HTTPPodBypass `json:"bypass,omitempty"`
	// BypassDropped counts the pods with a bypass annotation that Bypass leaves out; it does not set NodeStatus.Truncated.
	BypassDropped int64 `json:"bypassDropped,omitempty"`
	// FailOpenWindows are the node's latest gate windows, at most MaxStatusFailOpenWindows, oldest first. Older writers omit it.
	FailOpenWindows []HTTPFailOpenWindow `json:"failOpenWindows,omitempty"`
}

// HTTPFailOpenWindow is one time the node's health gate let allow pods go direct. OpenedAt is when an allow binding
// first failed open in the window, not when the gate left redirecting. After a lease lapse or a node-agent restart,
// it is when node-agent found the window, so pods may have gone direct before it. ClosedAt is when the gate
// redirected again, nil while the window is open.
type HTTPFailOpenWindow struct {
	OpenedAt metav1.Time  `json:"openedAt"`
	ClosedAt *metav1.Time `json:"closedAt,omitempty"`
}

// HTTPPodBypass is one bound pod's bypass annotation as applied on the node.
type HTTPPodBypass struct {
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Entries are the valid annotation entries, Invalid the rejected ones.
	Entries int64 `json:"entries"`
	Invalid int64 `json:"invalid"`
	// Names are the name and wildcard entries; NamesResolved have at least one live address.
	Names         int64 `json:"names"`
	NamesResolved int64 `json:"namesResolved"`
	// Destinations are the addresses written to the bypass map; DestinationsDropped were not, past the per-pod cap or on a failed write.
	Destinations        int64 `json:"destinations"`
	DestinationsDropped int64 `json:"destinationsDropped"`
	// NamesOff says why name entries are not resolved, at most MaxBypassNamesOffLength; empty when they are.
	NamesOff string `json:"namesOff,omitempty"`
	// ForgedAnswers counts DNS answers seen leaving the pod with its nameserver's address.
	ForgedAnswers int64 `json:"forgedAnswers"`
}

// NodeStatusName returns the canonical DNS-safe report name for a policy/node
// UID pair. Length-prefixing avoids ambiguous identity concatenation. Writers
// must use it to avoid duplicate reports; admission cannot query other objects.
func NodeStatusName(policyUID, nodeUID types.UID) string {
	identity := fmt.Sprintf("%d:%s%d:%s", len(policyUID), policyUID, len(nodeUID), nodeUID)
	return fmt.Sprintf("sandboxpolicy-%x", sha256.Sum256([]byte(identity)))
}
