package endpoint

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/kubescape/storage/pkg/mcp/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accessArgs holds, for every tool the endpoint serves, the arguments of a call
// that reads an object the test endpoint stores, without its namespace.
// TestEveryToolIsCheckedForTheCaller fails for a tool that is not listed here,
// so a new tool is tested for access before it is served.
var accessArgs = map[string]map[string]any{
	"list_vulnerability_manifests":               {},
	"list_vulnerabilities_in_manifest":           {"manifest_name": "nginx-1.21"},
	"list_vulnerability_matches_for_cve":         {"manifest_name": "nginx-1.21", "cve_id": "CVE-2017-12424"},
	"list_sboms":                                 {},
	"list_sbom_packages":                         {"sbom_name": "nginx-1.21"},
	"list_configuration_security_scan_manifests": {},
	"get_configuration_security_scan_manifest":   {"manifest_name": "deployment-web"},
	"list_configuration_security_scan_summaries": {},
	"failing_resources_by_control":               {"control_id": "C-0017"},
	"list_container_profiles":                    {},
	"get_container_profile":                      {"profile_name": "replicaset-web-7d4b9c-nginx"},
}

// reads counts the reads the test endpoint's storages served.
func (te *testEndpoint) reads() int {
	return te.lister.calls + te.sboms.calls + te.scans.calls + te.summaries.calls + te.profiles.calls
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
	te := newTestEndpoint(t, "kubescape")
	served := te.servedTools(t)
	require.NotEmpty(t, served)
	for _, name := range served {
		require.Contains(t, accessArgs, name, "add the tool to accessArgs, with arguments that read an object the test endpoint stores")
	}
	cert := te.frontCA.clientCert(t, frontProxyName)

	for _, name := range served {
		t.Run(name, func(t *testing.T) {
			call := func(namespace string) (string, bool) {
				args := map[string]any{}
				for k, v := range accessArgs[name] {
					args[k] = v
				}
				if namespace != "" {
					args["namespace"] = namespace
				}
				body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": name, "arguments": args}})
				require.NoError(t, err)
				te.attrs = nil
				return toolResult(t, te.call(t, "kagent", cert, agent, string(body)))
			}
			checked := func(namespace string) {
				t.Helper()
				require.NotEmpty(t, te.attrs, "the read was not checked")
				for _, a := range te.attrs {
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
			assert.Greater(t, te.reads(), before, "the tool read nothing")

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
	assert.Empty(t, unservedAccessArgs(served), "accessArgs lists tools the endpoint does not serve")
}

func unservedAccessArgs(served []string) []string {
	var extra []string
	for name := range accessArgs {
		if !slices.Contains(served, name) {
			extra = append(extra, name)
		}
	}
	return extra
}
