package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// policyReader holds n generated policies in namespace kubescape, named
// deployment-app-0, deployment-app-1, ...
func policyReader(n int) *memReader {
	r := newMemReader()
	for i := range n {
		name := fmt.Sprintf("app-%d", i)
		r.policies = append(r.policies, v1beta1.GeneratedNetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubescape", Name: "deployment-" + name, Labels: map[string]string{
				helpersv1.RelatedKindMetadataKey: "Deployment",
				helpersv1.RelatedNameMetadataKey: name,
			}},
			Spec: v1beta1.NetworkPolicy{
				Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1",
				Spec: v1beta1.NetworkPolicySpec{
					PolicyTypes: []v1beta1.PolicyType{v1beta1.PolicyTypeIngress, v1beta1.PolicyTypeEgress},
					Egress:      make([]v1beta1.NetworkPolicyEgressRule, i),
				},
			},
		})
	}
	return r
}

func callPolicyList(t *testing.T, r Reader, args map[string]any) listGeneratedNetworkPoliciesResult {
	t.Helper()
	res := callConfigScanTool(t, r, "list_generated_network_policies", args)
	require.False(t, res.IsError, resultText(t, res))
	var out listGeneratedNetworkPoliciesResult
	require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
	return out
}

// Storage returns every policy of the namespace at once, so the tool pages
// them with limit and offset, and next_offset leads through all of them.
func TestListGeneratedNetworkPoliciesPages(t *testing.T) {
	r := policyReader(7)
	var names []string
	args := map[string]any{"limit": 3.0}
	for range 3 {
		out := callPolicyList(t, r, args)
		assert.Equal(t, 7, out.Total)
		for _, p := range out.Policies {
			names = append(names, p.PolicyName)
		}
		if out.NextOffset == nil {
			assert.False(t, out.Truncated)
			break
		}
		assert.True(t, out.Truncated)
		args["offset"] = float64(*out.NextOffset)
	}
	assert.Equal(t, []string{"deployment-app-0", "deployment-app-1", "deployment-app-2", "deployment-app-3", "deployment-app-4", "deployment-app-5", "deployment-app-6"}, names)

	first := callPolicyList(t, r, map[string]any{"limit": 1.0})
	require.Len(t, first.Policies, 1)
	assert.Equal(t, generatedNetworkPolicyEntry{
		Namespace: "kubescape", PolicyName: "deployment-app-0",
		Workload:    networkPolicyWorkload{Kind: "Deployment", Name: "app-0"},
		PolicyTypes: []string{"Ingress", "Egress"},
	}, first.Policies[0])
	assert.Equal(t, 6, callPolicyList(t, r, map[string]any{"limit": 500.0, "offset": 6.0}).Policies[0].EgressRules)

	past := callPolicyList(t, r, map[string]any{"offset": 100.0})
	assert.Equal(t, 7, past.Total)
	assert.Empty(t, past.Policies)
	assert.NotNil(t, past.Policies, "an empty page is [] in JSON, not null")
	assert.Nil(t, past.NextOffset)
}

func TestListGeneratedNetworkPoliciesInvalidPage(t *testing.T) {
	for _, args := range []map[string]any{{"limit": 0.0}, {"limit": 501.0}, {"limit": 1.5}, {"offset": -1.0}, {"namespace": 3.0}} {
		res := callConfigScanTool(t, policyReader(1), "list_generated_network_policies", args)
		assert.True(t, res.IsError, "%v", args)
		assert.Contains(t, resultText(t, res), ErrCodeInvalidArgument, "%v", args)
	}
}

func TestGetGeneratedNetworkPolicy(t *testing.T) {
	r := policyReader(2)
	res := callConfigScanTool(t, r, "get_generated_network_policy", map[string]any{"policy_name": "deployment-app-1"})
	require.False(t, res.IsError, resultText(t, res))
	var out getGeneratedNetworkPolicyResult
	require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
	assert.Equal(t, "kubescape", out.Namespace)
	assert.Equal(t, networkPolicyWorkload{Kind: "Deployment", Name: "app-1"}, out.Workload)
	assert.Equal(t, "networking.k8s.io/v1", out.Policy.APIVersion)
	assert.Len(t, out.Policy.Spec.Egress, 1)
	assert.JSONEq(t, `[]`, string(mustField(t, resultText(t, res), "known_servers")), "a policy with no known servers says so with []")

	assert.Equal(t, []string{"no ingress rules: this policy allows no incoming traffic to the workload (none was recorded while it was profiled); once applied, incoming traffic is blocked unless another NetworkPolicy that selects the workload's pods allows it"}, out.Notes,
		"one egress rule and no ingress rule: only the ingress note")

	// app-0 has no rule in either direction: a note for each.
	res = callConfigScanTool(t, r, "get_generated_network_policy", map[string]any{"policy_name": "deployment-app-0"})
	require.False(t, res.IsError, resultText(t, res))
	out = getGeneratedNetworkPolicyResult{}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
	assert.Equal(t, []string{
		"no ingress rules: this policy allows no incoming traffic to the workload (none was recorded while it was profiled); once applied, incoming traffic is blocked unless another NetworkPolicy that selects the workload's pods allows it",
		"no egress rules: this policy allows no outgoing traffic from the workload, DNS included (none was recorded while it was profiled); once applied, outgoing traffic is blocked unless another NetworkPolicy that selects the workload's pods allows it",
	}, out.Notes)

	res = callConfigScanTool(t, r, "get_generated_network_policy", map[string]any{"policy_name": "deployment-app-9"})
	assert.True(t, res.IsError)
	assert.Contains(t, resultText(t, res), ErrCodeResourceNotFound)
}

func mustField(t *testing.T, text, field string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(text), &m))
	v, ok := m[field]
	require.True(t, ok, "no field %s in %s", field, text)
	return v
}

// A Reader that cannot read generated network policies, such as storage
// with disableVirtualCRDs, gets every other tool.
func TestNetworkPolicyToolsNeedANetworkPolicyReader(t *testing.T) {
	policyTools := []string{"list_generated_network_policies", "get_generated_network_policy"}
	without := server.NewMCPServer("test", "0")
	Register(without, &fakeReader{})
	for _, name := range policyTools {
		assert.Nil(t, without.GetTool(name))
	}
	with := server.NewMCPServer("test", "0")
	Register(with, newMemReader())
	for _, name := range policyTools {
		assert.NotNil(t, with.GetTool(name))
	}
}

// reorderingReader returns the namespace's policies in a different order on
// every list, as storage does when the container profiles it groups them from
// change order between two calls (one deleted and written again, say).
type reorderingReader struct {
	*memReader
	lists int
}

func (r *reorderingReader) ListGeneratedNetworkPolicies(ctx context.Context, namespace string, opts metav1.ListOptions) (*v1beta1.GeneratedNetworkPolicyList, error) {
	list, err := r.memReader.ListGeneratedNetworkPolicies(ctx, namespace, opts)
	if err != nil {
		return nil, err
	}
	r.lists++
	if r.lists%2 == 0 {
		slices.Reverse(list.Items)
	}
	return list, nil
}

// The pages follow the policies' names, not the order storage returns them
// in, so a change in that order between two pages neither skips nor repeats a
// policy.
func TestListGeneratedNetworkPoliciesPagesInNameOrder(t *testing.T) {
	// Without sorting, page 1 is app-1 and page 2, read after the order
	// flipped, is app-1 again: app-0 is never listed.
	r := &reorderingReader{memReader: policyReader(2)}
	slices.Reverse(r.policies)
	var names []string
	args := map[string]any{"limit": 1.0}
	for range 2 {
		out := callPolicyList(t, r, args)
		require.Len(t, out.Policies, 1)
		names = append(names, out.Policies[0].PolicyName)
		if out.NextOffset == nil {
			break
		}
		args["offset"] = float64(*out.NextOffset)
	}
	assert.Equal(t, []string{"deployment-app-0", "deployment-app-1"}, names)
}
