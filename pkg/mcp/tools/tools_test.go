package tools

import (
	"encoding/json"

	"testing"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToolsAreMarkedReadOnly(t *testing.T) {
	s := server.NewMCPServer("test", "0")
	Register(s, &fakeReader{})
	require.NotEmpty(t, s.ListTools())
	for name, tool := range s.ListTools() {
		a := tool.Tool.Annotations
		require.NotNil(t, a.ReadOnlyHint, name)
		require.NotNil(t, a.DestructiveHint, name)
		require.NotNil(t, a.OpenWorldHint, name)
		assert.True(t, *a.ReadOnlyHint, name)
		assert.False(t, *a.DestructiveHint, name)
		assert.False(t, *a.OpenWorldHint, name)
	}
}

func TestSizeHintsNameRegisteredTools(t *testing.T) {
	s := server.NewMCPServer("test", "0")
	Register(s, newMemReader())
	for name := range sizeHints {
		assert.NotNil(t, s.GetTool(name), "size hint for unknown tool %s", name)
		assert.Equal(t, sizeHints[name], SizeHint(name))
	}
	assert.Equal(t, "ask for less with the tool's paging or filters", SizeHint("not_a_tool"))
	// Every tool has its own way to a smaller answer, so a caller is never
	// told something it can't do.
	for _, tool := range Tools(newMemReader()) {
		assert.Contains(t, sizeHints, tool.Tool.Name, "no size hint for %s", tool.Tool.Name)
	}
}

func TestToolsWithResourceLinks(t *testing.T) {
	s := goldenServer(t, WithResourceLinks())
	for _, tc := range []struct {
		tool, namespace, list, items, nameKey, uriPrefix string
		templates                                        map[string]any
	}{
		{"list_vulnerability_manifests", "kubescape", "vulnerability_manifests", "manifests", "manifest_name", "kubescape://vulnerability-manifests/",
			map[string]any{
				"vulnerability_manifest_cve_list":    "kubescape://vulnerability-manifests/{namespace}/{manifest_name}/cve_list",
				"vulnerability_manifest_cve_details": "kubescape://vulnerability-manifests/{namespace}/{manifest_name}/cve_details/{cve_id}",
			}},
		{"list_configuration_security_scan_manifests", "default", "configuration_manifests", "manifests", "manifest_name", "kubescape://configuration-manifests/",
			map[string]any{"configuration_manifest_details": "kubescape://configuration-manifests/{namespace}/{manifest_name}"}},
		{"list_container_profiles", "kubescape", "container_profiles", "profiles", "profile_name", "kubescape://container-profiles/",
			map[string]any{"container_profile_details": "kubescape://container-profiles/{namespace}/{profile_name}"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			var result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			call := map[string]any{"name": tc.tool, "arguments": map[string]any{"namespace": tc.namespace}}
			require.NoError(t, json.Unmarshal(handle(t, s, "tools/call", call), &result))
			require.Len(t, result.Content, 1)
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(result.Content[0].Text), &got))
			assert.Equal(t, tc.templates, got["available_templates"])
			items := got[tc.list].(map[string]any)[tc.items].([]any)
			require.NotEmpty(t, items)
			for _, it := range items {
				item := it.(map[string]any)
				assert.Equal(t, tc.uriPrefix+item["namespace"].(string)+"/"+item[tc.nameKey].(string), item["resource_uri"])
			}
		})
	}
}

func TestWithNamespaceDescription(t *testing.T) {
	const desc = "Namespace to list (optional, default all namespaces)"
	before := listSBOMsTool.InputSchema.Properties["namespace"]
	for _, tool := range Tools(&fakeReader{}, WithNamespaceDescription("list_sboms", desc)) {
		ns := tool.Tool.InputSchema.Properties["namespace"].(map[string]any)
		if tool.Tool.Name == "list_sboms" {
			assert.Equal(t, desc, ns["description"])
			assert.Equal(t, "string", ns["type"])
		} else {
			assert.NotEqual(t, desc, ns["description"], tool.Tool.Name)
		}
	}
	assert.Equal(t, before, listSBOMsTool.InputSchema.Properties["namespace"], "the shared tool definition changed")
	assert.NotEqual(t, desc, Tools(&fakeReader{})[3].Tool.InputSchema.Properties["namespace"].(map[string]any)["description"])
}

// toolHandler returns the handler of the tool named name.
func toolHandler(t *testing.T, r Reader, name string, opts ...Option) server.ToolHandlerFunc {
	t.Helper()
	for _, tool := range Tools(r, opts...) {
		if tool.Tool.Name == name {
			return tool.Handler
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

// A Reader that cannot read configuration scan summaries, such as one built
// before they were added, still gets every other tool.
func TestSummaryToolNeedsASummaryReader(t *testing.T) {
	summaryTools := []string{"list_configuration_security_scan_summaries", "failing_resources_by_control"}
	without := server.NewMCPServer("test", "0")
	Register(without, &fakeReader{})
	for _, name := range summaryTools {
		assert.Nil(t, without.GetTool(name))
	}
	assert.NotNil(t, without.GetTool("list_configuration_security_scan_manifests"))

	with := server.NewMCPServer("test", "0")
	Register(with, newMemReader())
	for _, name := range summaryTools {
		assert.NotNil(t, with.GetTool(name))
	}
	// memReader also reads generated network policies, which add two tools.
	assert.Len(t, with.ListTools(), len(without.ListTools())+len(summaryTools)+2)
}

func TestContinueArg(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  string
		ok    bool
	}{
		{"absent", nil, "", true},
		{"string", "404", "404", true},
		{"opaque string", "eyJ2IjoxfQ", "eyJ2IjoxfQ", true},
		{"whole number", 404.0, "404", true},
		{"zero", 0.0, "0", true},
		{"largest exact whole number", 9007199254740991.0, "9007199254740991", true},
		{"2^53", 9007199254740992.0, "", false},
		{"fraction", 4.5, "", false},
		{"negative", -1.0, "", false},
		{"above 2^53", 1e300, "", false},
		{"bool", true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{}
			if tc.value != nil {
				args["continue"] = tc.value
			}
			got, toolErr := continueArg(args)
			if !tc.ok {
				require.NotNil(t, toolErr)
				assert.True(t, toolErr.IsError)
				return
			}
			require.Nil(t, toolErr)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestContinueArgDecodedFromJSON reads the arguments the way the MCP server
// does, from the request's JSON, so rounding during decoding is covered too.
func TestContinueArgDecodedFromJSON(t *testing.T) {
	for _, tc := range []struct {
		json string
		want string
		ok   bool
	}{
		{`{"continue":373}`, "373", true},
		{`{"continue":"373"}`, "373", true},
		{`{"continue":9007199254740991}`, "9007199254740991", true},
		{`{"continue":9007199254740992}`, "", false},
		{`{"continue":9007199254740993}`, "", false}, // decodes to 2^53
		{`{"continue":1e3}`, "1000", true},
		{`{"continue":4.5}`, "", false},
		{`{"continue":-1}`, "", false},
	} {
		t.Run(tc.json, func(t *testing.T) {
			var args map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.json), &args))
			got, toolErr := continueArg(args)
			if !tc.ok {
				require.NotNil(t, toolErr)
				assert.True(t, toolErr.IsError)
				return
			}
			require.Nil(t, toolErr)
			assert.Equal(t, tc.want, got)
		})
	}
}
