package tools

import (
	"cmp"
	"context"
	"slices"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GeneratedNetworkPolicyReader reads the NetworkPolicies storage generates
// from the traffic in workloads' container profiles. It is separate from
// Reader so that a Reader without it keeps building, and so that storage can
// leave these tools out when it does not serve generatednetworkpolicies
// (disableVirtualCRDs): the tools are only added when the Reader also
// implements it.
type GeneratedNetworkPolicyReader interface {
	ListGeneratedNetworkPolicies(ctx context.Context, namespace string, opts metav1.ListOptions) (*v1beta1.GeneratedNetworkPolicyList, error)
	GetGeneratedNetworkPolicy(ctx context.Context, namespace, name string) (*v1beta1.GeneratedNetworkPolicy, error)
}

const (
	defaultNetworkPolicyLimit = 100
	maxNetworkPolicyLimit     = 500
)

var listGeneratedNetworkPoliciesTool = readOnlyTool(
	"list_generated_network_policies",
	mcp.WithDescription("List the NetworkPolicies Kubescape suggests for the workloads of a namespace, one per workload, generated from the traffic recorded in the workload's container profiles: only what the workload was seen to use is allowed. Each entry gives the workload and the size of its policy; get_generated_network_policy returns the policy itself. Nothing is applied to the cluster"),
	mcp.WithString("namespace",
		mcp.Description("Namespace to list (optional, defaults to the namespace in the endpoint's URL)"),
	),
	mcp.WithNumber("limit",
		mcp.Description("Maximum number of policies to return (optional, default 100, maximum 500)"),
	),
	mcp.WithNumber("offset",
		mcp.Description("Number of policies to skip; pass the previous response's next_offset to get the next page (optional, default 0). Policies are listed by name and generated again on every call, so a workload added or removed between two pages can move the others by one"),
	),
)

var getGeneratedNetworkPolicyTool = readOnlyTool(
	"get_generated_network_policy",
	mcp.WithDescription("Get the NetworkPolicy Kubescape suggests for one workload: a networking.k8s.io/v1 NetworkPolicy that allows only the traffic recorded in the workload's container profiles, ready to review and apply, and the known servers (DNS names) behind its IP blocks. notes say when the policy allows no traffic in a direction. Nothing is applied to the cluster"),
	mcp.WithString("namespace",
		mcp.Description("Namespace of the workload (optional, defaults to the namespace in the endpoint's URL)"),
	),
	mcp.WithString("policy_name",
		mcp.Required(),
		mcp.Description("Name of the policy, as returned by list_generated_network_policies: the workload's kind in lower case and its name, for example deployment-nginx"),
	),
)

// networkPolicyWorkload is the workload a generated policy is for, from the
// labels storage copies from its container profiles.
type networkPolicyWorkload struct {
	Kind string `json:"kind,omitempty"`
	Name string `json:"name,omitempty"`
}

func policyWorkload(p *v1beta1.GeneratedNetworkPolicy) networkPolicyWorkload {
	return networkPolicyWorkload{
		Kind: p.Labels[helpersv1.RelatedKindMetadataKey],
		Name: p.Labels[helpersv1.RelatedNameMetadataKey],
	}
}

type generatedNetworkPolicyEntry struct {
	Namespace    string                `json:"namespace"`
	PolicyName   string                `json:"policy_name"`
	Workload     networkPolicyWorkload `json:"workload"`
	PolicyTypes  []string              `json:"policy_types"`
	IngressRules int                   `json:"ingress_rules"`
	EgressRules  int                   `json:"egress_rules"`
	// KnownServers counts the addresses in the policy that storage could
	// name from its known servers, such as a cloud provider's API.
	KnownServers int `json:"known_servers"`
}

type listGeneratedNetworkPoliciesResult struct {
	pageInfo
	Policies []generatedNetworkPolicyEntry `json:"policies"`
}

func listGeneratedNetworkPolicies(r GeneratedNetworkPolicyReader) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		namespace, toolErr := stringArg(args, "namespace")
		if toolErr != nil {
			return toolErr, nil
		}
		if namespace == "" {
			namespace = defaultNamespace(ctx)
		}
		p, toolErr := parsePage(args, defaultNetworkPolicyLimit, maxNetworkPolicyLimit)
		if toolErr != nil {
			return toolErr, nil
		}
		// Storage generates every policy of the namespace on each list and
		// returns them in one answer, without a continue token, so the page is
		// cut here.
		list, err := r.ListGeneratedNetworkPolicies(ctx, namespace, metav1.ListOptions{})
		if err != nil {
			return readError(err)
		}
		entries := make([]generatedNetworkPolicyEntry, 0, len(list.Items))
		for i := range list.Items {
			np := &list.Items[i]
			types := make([]string, 0, len(np.Spec.Spec.PolicyTypes))
			for _, t := range np.Spec.Spec.PolicyTypes {
				types = append(types, string(t))
			}
			entries = append(entries, generatedNetworkPolicyEntry{
				Namespace:    np.Namespace,
				PolicyName:   np.Name,
				Workload:     policyWorkload(np),
				PolicyTypes:  types,
				IngressRules: len(np.Spec.Spec.Ingress),
				EgressRules:  len(np.Spec.Spec.Egress),
				KnownServers: len(np.PoliciesRef),
			})
		}
		// Storage returns the policies in the order of the container profiles
		// it makes them from, which can change between two calls. Pages follow
		// the policies' names instead, so that a change in that order does
		// not skip or repeat a policy.
		slices.SortFunc(entries, func(a, b generatedNetworkPolicyEntry) int {
			return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.PolicyName, b.PolicyName))
		})
		var result listGeneratedNetworkPoliciesResult
		result.Policies, result.pageInfo = paginate(entries, p)
		return jsonResult(result)
	}
}

type getGeneratedNetworkPolicyResult struct {
	Namespace  string                `json:"namespace"`
	PolicyName string                `json:"policy_name"`
	Workload   networkPolicyWorkload `json:"workload"`
	// Policy is the NetworkPolicy to apply.
	Policy v1beta1.NetworkPolicy `json:"policy"`
	// KnownServers name the addresses in the policy that storage recognised.
	KnownServers []v1beta1.PolicyRef `json:"known_servers"`
	// Notes name the directions the policy allows no traffic in.
	Notes []string `json:"notes,omitempty"`
}

// policyNotes says which directions this policy allows no traffic in: a
// policy type with no rules, which is what storage writes for a workload that
// had no such traffic while it was profiled. Kubernetes allows the union of
// every NetworkPolicy that selects a pod, so whether the traffic is blocked
// once applied depends on the cluster's other policies; the notes say only
// what this one allows.
func policyNotes(spec *v1beta1.NetworkPolicySpec) []string {
	var notes []string
	for _, t := range spec.PolicyTypes {
		switch {
		case t == v1beta1.PolicyTypeIngress && len(spec.Ingress) == 0:
			notes = append(notes, "no ingress rules: this policy allows no incoming traffic to the workload (none was recorded while it was profiled); once applied, incoming traffic is blocked unless another NetworkPolicy that selects the workload's pods allows it")
		case t == v1beta1.PolicyTypeEgress && len(spec.Egress) == 0:
			notes = append(notes, "no egress rules: this policy allows no outgoing traffic from the workload, DNS included (none was recorded while it was profiled); once applied, outgoing traffic is blocked unless another NetworkPolicy that selects the workload's pods allows it")
		}
	}
	return notes
}

func getGeneratedNetworkPolicy(r GeneratedNetworkPolicyReader) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		namespace, toolErr := stringArg(args, "namespace")
		if toolErr != nil {
			return toolErr, nil
		}
		if namespace == "" {
			namespace = defaultNamespace(ctx)
		}
		name, toolErr := requiredStringArg(args, "policy_name")
		if toolErr != nil {
			return toolErr, nil
		}
		np, err := r.GetGeneratedNetworkPolicy(ctx, namespace, name)
		if err != nil {
			return readError(err)
		}
		result := getGeneratedNetworkPolicyResult{
			Namespace:    np.Namespace,
			PolicyName:   np.Name,
			Workload:     policyWorkload(np),
			Policy:       np.Spec,
			KnownServers: np.PoliciesRef,
			Notes:        policyNotes(&np.Spec.Spec),
		}
		if result.KnownServers == nil {
			result.KnownServers = []v1beta1.PolicyRef{}
		}
		return jsonResult(result)
	}
}
