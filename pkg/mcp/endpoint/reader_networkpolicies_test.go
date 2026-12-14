package endpoint

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/mcp/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
)

type fakePolicies struct {
	rest.TableConvertor
	calls int
	info  *genericapirequest.RequestInfo
	items []softwarecomposition.GeneratedNetworkPolicy
}

func (f *fakePolicies) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	f.calls++
	f.info, _ = genericapirequest.RequestInfoFrom(ctx)
	namespace := genericapirequest.NamespaceValue(ctx)
	for i := range f.items {
		if f.items[i].Namespace == namespace && f.items[i].Name == name {
			return &f.items[i], nil
		}
	}
	return nil, apierrors.NewNotFound(softwarecomposition.Resource("generatednetworkpolicies"), name)
}

func (f *fakePolicies) New() runtime.Object { return &softwarecomposition.GeneratedNetworkPolicy{} }
func (f *fakePolicies) Destroy()            {}
func (f *fakePolicies) NewList() runtime.Object {
	return &softwarecomposition.GeneratedNetworkPolicyList{}
}

func (f *fakePolicies) List(ctx context.Context, _ *metainternalversion.ListOptions) (runtime.Object, error) {
	f.calls++
	f.info, _ = genericapirequest.RequestInfoFrom(ctx)
	return &softwarecomposition.GeneratedNetworkPolicyList{Items: f.items}, nil
}

// withPolicies serves policies as generatednetworkpolicies, and lets the
// caller list and get them in allowedNS.
func withPolicies(policies *fakePolicies, allowedNS string, attrs *[]authorizer.Attributes) func(*Config) {
	return func(c *Config) {
		c.GeneratedNetworkPolicies = policies
		next := c.Authorizer
		c.Authorizer = authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
			if a.GetResource() != "generatednetworkpolicies" {
				return next.Authorize(ctx, a)
			}
			*attrs = append(*attrs, a)
			if (a.GetVerb() == "list" || a.GetVerb() == "get") && a.GetNamespace() == allowedNS {
				return authorizer.DecisionAllow, "", nil
			}
			return authorizer.DecisionNoOpinion, "", nil
		})
	}
}

func listedTools(t *testing.T, te *testEndpoint) []string {
	t.Helper()
	rec := te.call(t, "kagent", te.frontCA.clientCert(t, frontProxyName), agent, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
	var names []string
	for _, tool := range resp.Result.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// Storage with disableVirtualCRDs has no generatednetworkpolicies: the
// endpoint serves every other tool.
func TestNetworkPolicyToolsOnlyWhenStorageServesThem(t *testing.T) {
	without := listedTools(t, newTestEndpoint(t, "kubescape"))
	assert.NotContains(t, without, "list_generated_network_policies")
	assert.NotContains(t, without, "get_generated_network_policy")
	assert.Contains(t, without, "list_container_profiles")

	var attrs []authorizer.Attributes
	with := listedTools(t, newTestEndpoint(t, "kubescape", withPolicies(&fakePolicies{}, "kubescape", &attrs)))
	assert.Contains(t, with, "list_generated_network_policies")
	assert.Contains(t, with, "get_generated_network_policy")
	assert.Len(t, with, len(without)+2)
}

func TestGeneratedNetworkPolicyReadsAreCheckedForTheCaller(t *testing.T) {
	policies := &fakePolicies{items: []softwarecomposition.GeneratedNetworkPolicy{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "kubescape", Name: "deployment-web"},
			Spec: softwarecomposition.NetworkPolicy{Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1",
				Spec: softwarecomposition.NetworkPolicySpec{PolicyTypes: []softwarecomposition.PolicyType{softwarecomposition.PolicyTypeEgress}}}},
	}}
	var attrs []authorizer.Attributes
	te := newTestEndpoint(t, "kubescape", withPolicies(policies, "kubescape", &attrs))
	cert := te.frontCA.clientCert(t, frontProxyName)
	call := func(tool, args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
	}

	// list: checked as "kubectl get generatednetworkpolicies -n kubescape".
	text, isError := toolResult(t, te.call(t, "kagent", cert, agent, call("list_generated_network_policies", `{"namespace":"kubescape"}`)))
	require.False(t, isError, text)
	assert.Contains(t, text, `"policy_name":"deployment-web"`)
	require.Len(t, attrs, 1)
	assert.Equal(t, []any{"list", "generatednetworkpolicies", "kubescape", ""},
		[]any{attrs[0].GetVerb(), attrs[0].GetResource(), attrs[0].GetNamespace(), attrs[0].GetName()})
	require.NotNil(t, policies.info)
	assert.Equal(t, []string{"list", "generatednetworkpolicies", "kubescape"}, []string{policies.info.Verb, policies.info.Resource, policies.info.Namespace})

	// get: checked as "kubectl get generatednetworkpolicies deployment-web -n kubescape".
	text, isError = toolResult(t, te.call(t, "kagent", cert, agent, call("get_generated_network_policy", `{"namespace":"kubescape","policy_name":"deployment-web"}`)))
	require.False(t, isError, text)
	assert.Contains(t, text, `"apiVersion":"networking.k8s.io/v1"`)
	require.Len(t, attrs, 2)
	assert.Equal(t, []any{"get", "generatednetworkpolicies", "kubescape", "deployment-web"},
		[]any{attrs[1].GetVerb(), attrs[1].GetResource(), attrs[1].GetNamespace(), attrs[1].GetName()})
	assert.Equal(t, []string{"get", "generatednetworkpolicies", "kubescape", "deployment-web"},
		[]string{policies.info.Verb, policies.info.Resource, policies.info.Namespace, policies.info.Name})

	// Denied in the path namespace: RBAC_DENIED and nothing is read.
	for _, tc := range []struct{ tool, args, message string }{
		{"list_generated_network_policies", `{}`, `cannot list resource "generatednetworkpolicies"`},
		{"get_generated_network_policy", `{"policy_name":"deployment-web"}`, `cannot get resource "generatednetworkpolicies"`},
	} {
		text, isError = toolResult(t, te.call(t, "kagent", cert, agent, call(tc.tool, tc.args)))
		require.True(t, isError)
		var toolErr tools.ToolError
		require.NoError(t, json.Unmarshal([]byte(text), &toolErr))
		assert.Equal(t, tools.ErrCodeRBACDenied, toolErr.Code)
		assert.Contains(t, toolErr.Message, tc.message)
	}
	assert.Equal(t, 2, policies.calls)
}
