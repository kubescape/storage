package tools

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getToolsByObject lists the tools that read one object by name, with the
// arguments that name a missing one and the list tool that finds it.
var getToolsByObject = []struct {
	tool, listTool string
	args           map[string]any
}{
	{"list_vulnerabilities_in_manifest", "list_vulnerability_manifests", map[string]any{"manifest_name": "missing"}},
	{"list_vulnerability_matches_for_cve", "list_vulnerability_manifests", map[string]any{"manifest_name": "missing", "cve_id": "CVE-2024-0001"}},
	{"list_sbom_packages", "list_sboms", map[string]any{"sbom_name": "missing"}},
	{"get_configuration_security_scan_manifest", "list_configuration_security_scan_manifests", map[string]any{"manifest_name": "missing"}},
	{"get_container_profile", "list_container_profiles", map[string]any{"profile_name": "missing"}},
}

func callGetTool(t *testing.T, ctx context.Context, tool string, args map[string]any) ToolError {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	res, err := toolHandler(t, newMemReader(), tool)(ctx, req)
	require.NoError(t, err)
	return toolErrorOf(t, res)
}

// A missing object names the namespace that was searched and the tool that
// lists the objects there, so an agent can tell a wrong name from a wrong
// namespace (#570).
func TestGetToolsNotFoundNamesTheNamespace(t *testing.T) {
	for _, tt := range getToolsByObject {
		t.Run(tt.tool+"/explicit namespace", func(t *testing.T) {
			args := map[string]any{"namespace": "demo"}
			for k, v := range tt.args {
				args[k] = v
			}
			te := callGetTool(t, WithDefaultNamespace(context.Background(), "kubescape"), tt.tool, args)
			assert.Equal(t, ErrCodeResourceNotFound, te.Code)
			assert.Contains(t, te.Message, `"missing" not found in namespace "demo"`)
			assert.Contains(t, te.Message, tt.listTool)
			assert.Equal(t, "demo", te.Details["namespace"])
			assert.Equal(t, "missing", te.Details["name"])
		})
		t.Run(tt.tool+"/endpoint default namespace", func(t *testing.T) {
			te := callGetTool(t, WithDefaultNamespace(context.Background(), "team-a"), tt.tool, tt.args)
			assert.Contains(t, te.Message, `not found in namespace "team-a"`)
			assert.Equal(t, "team-a", te.Details["namespace"])
		})
		// kubescape mcpserver gives no default: the reader picks it when it
		// reads, so the tool cannot name it but says how to choose one.
		t.Run(tt.tool+"/no namespace known", func(t *testing.T) {
			te := callGetTool(t, context.Background(), tt.tool, tt.args)
			assert.Equal(t, ErrCodeResourceNotFound, te.Code)
			assert.Contains(t, te.Message, "the reader's default namespace")
			assert.Contains(t, te.Message, tt.listTool)
			assert.NotContains(t, te.Message, `namespace ""`)
			assert.NotContains(t, te.Details, "namespace")
		})
	}
}
