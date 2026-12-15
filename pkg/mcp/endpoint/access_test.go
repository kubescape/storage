package endpoint

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/mcp/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authorization/authorizer"
)

// accessCase is one call of a tool: arguments that read objects the test
// endpoint stores, without the namespace, and what to store first, if
// anything.
type accessCase struct {
	name  string
	tool  string
	args  map[string]any
	setup func(te *testEndpoint)
}

// accessCases holds a call for every tool the endpoint serves, and more than
// one when a tool reads more for some data.
// TestEveryToolIsCheckedForTheCaller fails for a served tool that has no case
// here, so a new tool is tested for access before it is served.
var accessCases = []accessCase{
	{tool: "list_vulnerability_manifests", args: map[string]any{}},
	{tool: "list_vulnerabilities_in_manifest", args: map[string]any{"manifest_name": "nginx-1.21"}},
	// A workload's filtered report is read with its image's full report,
	// which the tool finds with a list and reads with a second get.
	{name: "list_vulnerabilities_in_manifest/filtered_report", tool: "list_vulnerabilities_in_manifest",
		args: map[string]any{"manifest_name": "deployment-web-nginx"}, setup: storeFilteredReport},
	{tool: "list_vulnerability_matches_for_cve", args: map[string]any{"manifest_name": "nginx-1.21", "cve_id": "CVE-2017-12424"}},
	{tool: "list_sboms", args: map[string]any{}},
	{tool: "list_sbom_packages", args: map[string]any{"sbom_name": "nginx-1.21"}},
	{tool: "list_configuration_security_scan_manifests", args: map[string]any{}},
	{tool: "get_configuration_security_scan_manifest", args: map[string]any{"manifest_name": "deployment-web"}},
	{tool: "list_configuration_security_scan_summaries", args: map[string]any{}},
	{tool: "failing_resources_by_control", args: map[string]any{"control_id": "C-0017"}},
	{tool: "list_container_profiles", args: map[string]any{}},
	{tool: "get_container_profile", args: map[string]any{"profile_name": "replicaset-web-7d4b9c-nginx"}},
	{tool: "list_generated_network_policies", args: map[string]any{}},
	{tool: "get_generated_network_policy", args: map[string]any{"policy_name": "deployment-web"}},
}

// accessEndpoint is a test endpoint that also serves generated network
// policies, as storage does unless disableVirtualCRDs is set, so that every
// tool the endpoint can serve is served.
type accessEndpoint struct {
	*testEndpoint
	policies    *fakePolicies
	policyAttrs []authorizer.Attributes
}

func newAccessEndpoint(t *testing.T) *accessEndpoint {
	t.Helper()
	ae := &accessEndpoint{policies: &fakePolicies{items: []softwarecomposition.GeneratedNetworkPolicy{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "kubescape", Name: "deployment-web"},
			Spec: softwarecomposition.NetworkPolicy{Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1"}},
	}}}
	ae.testEndpoint = newTestEndpoint(t, "kubescape", withPolicies(ae.policies, "kubescape", &ae.policyAttrs))
	return ae
}

// checks returns the access checks made since the last reset, of every
// resource.
func (ae *accessEndpoint) checks() []authorizer.Attributes {
	return append(slices.Clone(ae.attrs), ae.policyAttrs...)
}

func (ae *accessEndpoint) resetChecks() {
	ae.attrs, ae.policyAttrs = nil, nil
}

// storeFilteredReport adds a workload's filtered report and its image's full
// report, as kubevuln writes them, to the namespace the test endpoint allows.
func storeFilteredReport(te *testEndpoint) {
	const imageID = "docker.io/library/nginx@sha256:0d17b565c37bcbd895e9d92315a05c1c3c9a29f762b011a10c54a66cd53c9b31"
	match := softwarecomposition.Match{
		Vulnerability: softwarecomposition.Vulnerability{VulnerabilityMetadata: softwarecomposition.VulnerabilityMetadata{ID: "CVE-2017-12424", Severity: "Critical"}},
		Artifact:      softwarecomposition.GrypePackage{Name: "login", Version: "1:4.4-4.1", Type: "deb"},
	}
	te.lister.items = append(te.lister.items,
		softwarecomposition.VulnerabilityManifest{ObjectMeta: metav1.ObjectMeta{Namespace: te.allowedNS, Name: "deployment-web-nginx",
			Labels:      map[string]string{helpersv1.ContextMetadataKey: helpersv1.ContextMetadataKeyFiltered},
			Annotations: map[string]string{helpersv1.ImageIDMetadataKey: imageID, helpersv1.WlidMetadataKey: "wlid://cluster-kind/namespace-default/deployment-web"}},
			Spec: softwarecomposition.VulnerabilityManifestSpec{Payload: softwarecomposition.GrypeDocument{Matches: []softwarecomposition.Match{match}}}},
		softwarecomposition.VulnerabilityManifest{ObjectMeta: metav1.ObjectMeta{Namespace: te.allowedNS, Name: "nginx-0d17b5",
			Labels:      map[string]string{helpersv1.ContextMetadataKey: helpersv1.ContextMetadataKeyNonFiltered},
			Annotations: map[string]string{helpersv1.ImageIDMetadataKey: imageID}},
			Spec: softwarecomposition.VulnerabilityManifestSpec{Payload: softwarecomposition.GrypeDocument{Matches: []softwarecomposition.Match{match}}}},
	)
}

// reads counts the reads the test endpoint's storages served.
func (ae *accessEndpoint) reads() int {
	return ae.lister.calls + ae.sboms.calls + ae.scans.calls + ae.summaries.calls + ae.profiles.calls + ae.policies.calls
}

// servedTools returns the names tools/list gives.
func (te *testEndpoint) servedTools(t *testing.T) []string {
	t.Helper()
	cert := te.frontCA.clientCert(t, frontProxyName)
	rec := te.call(t, "kagent", cert, agent, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
	names := make([]string, 0, len(resp.Result.Tools))
	for _, tool := range resp.Result.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// Every tool, called by an agent that may read only "kubescape": in that
// namespace it answers, and every check is made for the agent in it; in the
// namespace of the endpoint's URL (no namespace argument) and in another
// namespace it answers RBAC_DENIED, and nothing is read.
func TestEveryToolIsCheckedForTheCaller(t *testing.T) {
	served := newAccessEndpoint(t).servedTools(t)
	require.NotEmpty(t, served)
	for _, name := range served {
		require.True(t, slices.ContainsFunc(accessCases, func(c accessCase) bool { return c.tool == name }),
			"add a case for %s to accessCases, with arguments that read objects the test endpoint stores", name)
	}
	for _, c := range accessCases {
		require.Contains(t, served, c.tool, "accessCases has a tool the endpoint does not serve")
	}

	for _, c := range accessCases {
		name := c.name
		if name == "" {
			name = c.tool
		}
		t.Run(name, func(t *testing.T) {
			te := newAccessEndpoint(t)
			if c.setup != nil {
				c.setup(te.testEndpoint)
			}
			cert := te.frontCA.clientCert(t, frontProxyName)
			call := func(namespace string) (string, bool) {
				args := map[string]any{}
				for k, v := range c.args {
					args[k] = v
				}
				if namespace != "" {
					args["namespace"] = namespace
				}
				body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": c.tool, "arguments": args}})
				require.NoError(t, err)
				te.resetChecks()
				return toolResult(t, te.call(t, "kagent", cert, agent, string(body)))
			}
			checked := func(namespace string) {
				t.Helper()
				require.NotEmpty(t, te.checks(), "the read was not checked")
				for _, a := range te.checks() {
					assert.Equal(t, agent.Name, a.GetUser().GetName())
					assert.Equal(t, agent.Groups, a.GetUser().GetGroups())
					assert.Equal(t, namespace, a.GetNamespace())
					assert.Contains(t, []string{"get", "list"}, a.GetVerb())
					assert.Equal(t, "spdx.softwarecomposition.kubescape.io", a.GetAPIGroup())
				}
			}

			before := te.reads()
			text, isError := call("kubescape")
			require.False(t, isError, text)
			checked("kubescape")
			// Every read is checked first: as many checks as reads.
			assert.Len(t, te.checks(), te.reads()-before, "a read was not checked")

			for _, denied := range []struct{ arg, namespace string }{
				{"", "kagent"},         // the namespace in the endpoint's URL
				{"default", "default"}, // another namespace
			} {
				before := te.reads()
				text, isError := call(denied.arg)
				require.True(t, isError, "namespace %q: %s", denied.namespace, text)
				var toolErr tools.ToolError
				require.NoError(t, json.Unmarshal([]byte(text), &toolErr), text)
				assert.Equal(t, tools.ErrCodeRBACDenied, toolErr.Code, text)
				assert.Contains(t, toolErr.Message, fmt.Sprintf(`in the namespace %q`, denied.namespace))
				checked(denied.namespace)
				assert.Equal(t, before, te.reads(), "namespace %q: read before the check", denied.namespace)
			}
		})
	}
}
