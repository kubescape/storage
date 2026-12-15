package tools

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The golden files pin what an agent sees: the tool list with its argument
// schemas, and the answers to fixed calls on the objects in testdata, which
// are cut from a real grype scan and syft SBOM of nginx (kubevuln's testdata)
// from configuration scans that kubescape stored on a kind cluster, and from
// the container profile in storage's network policy testdata, and the
// network policy storage generates from that profile. kubescape
// mcpserver serves the same tools, so its tests can read these files from the
// storage module to check that both answer the same way.
//
// After an intended change, rewrite them with
//
//	go test ./pkg/mcp/tools -run TestGolden -update
var update = flag.Bool("update", false, "rewrite testdata/golden from the current tools")

// goldenNamespace is the namespace in the endpoint's URL for every call.
const goldenNamespace = "kagent"

type goldenCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// goldenResult is one call and the tool's answer. Response is the tool's JSON
// text, unpacked.
type goldenResult struct {
	Call     goldenCall      `json:"call"`
	IsError  bool            `json:"isError"`
	Response json.RawMessage `json:"response"`
}

var goldenCalls = []struct {
	file string
	call goldenCall
}{
	{"list_vulnerability_manifests/both", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": "kubescape"}}},
	{"list_vulnerability_manifests/image", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": "kubescape", "level": "image"}}},
	{"list_vulnerability_manifests/workload", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": "kubescape", "level": "workload"}}},
	{"list_vulnerability_manifests/path_namespace", goldenCall{"list_vulnerability_manifests", map[string]any{}}},
	{"list_vulnerability_manifests/forbidden", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": restrictedNamespace}}},
	{"list_vulnerability_manifests/invalid_level", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": "kubescape", "level": "all"}}},
	{"list_vulnerability_manifests/limit", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": "kubescape", "limit": 1.0}}},
	{"list_vulnerability_manifests/invalid_limit", goldenCall{"list_vulnerability_manifests", map[string]any{"namespace": "kubescape", "limit": 101.0}}},

	{"list_vulnerabilities_in_manifest/default", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9"}}},
	{"list_vulnerabilities_in_manifest/high_fixable", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "min_severity": "High", "fixable_only": true}}},
	{"list_vulnerabilities_in_manifest/details", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "include_details": true, "limit": 1}}},
	{"list_vulnerabilities_in_manifest/second_page", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "limit": 3, "offset": 3}}},
	{"list_vulnerabilities_in_manifest/narrow_on_top_of_filters", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "min_severity": "High", "limit": 1.0}}},
	{"list_vulnerabilities_in_manifest/truncated_nothing_to_narrow", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "min_severity": "Critical", "fixable_only": true, "limit": 1.0}}},
	{"list_vulnerabilities_in_manifest/workload", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "deployment-web-nginx-8b1f2c"}}},
	{"list_vulnerabilities_in_manifest/workload_all_packages", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "deployment-web-nginx-8b1f2c", "loaded_only": false}}},
	{"list_vulnerabilities_in_manifest/workload_narrow_to_loaded", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "deployment-web-nginx-8b1f2c", "loaded_only": false, "limit": 1.0}}},
	{"list_vulnerabilities_in_manifest/image_loaded_only", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "loaded_only": true}}},
	{"list_vulnerabilities_in_manifest/not_found", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"manifest_name": "nginx-32fdf9"}}},
	{"list_vulnerabilities_in_manifest/forbidden", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": restrictedNamespace, "manifest_name": "redis-a1c3e5"}}},
	{"list_vulnerabilities_in_manifest/invalid_severity", goldenCall{"list_vulnerabilities_in_manifest", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "min_severity": "Severe"}}},

	{"list_vulnerability_matches_for_cve/two_packages", goldenCall{"list_vulnerability_matches_for_cve", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "cve_id": "CVE-2017-12424"}}},
	{"list_vulnerability_matches_for_cve/no_match", goldenCall{"list_vulnerability_matches_for_cve", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "cve_id": "CVE-2021-44228"}}},
	{"list_vulnerability_matches_for_cve/paged", goldenCall{"list_vulnerability_matches_for_cve", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9", "cve_id": "CVE-2017-12424", "limit": 1.0, "offset": 1.0}}},
	{"list_vulnerability_matches_for_cve/no_cve", goldenCall{"list_vulnerability_matches_for_cve", map[string]any{"namespace": "kubescape", "manifest_name": "nginx-32fdf9"}}},

	{"list_sboms/namespace", goldenCall{"list_sboms", map[string]any{"namespace": "kubescape"}}},
	{"list_sboms/path_namespace", goldenCall{"list_sboms", map[string]any{}}},
	{"list_sboms/forbidden", goldenCall{"list_sboms", map[string]any{"namespace": restrictedNamespace}}},
	{"list_sboms/limit", goldenCall{"list_sboms", map[string]any{"namespace": "kubescape", "limit": 1.0}}},
	{"list_sboms/limit_next_page", goldenCall{"list_sboms", map[string]any{"namespace": "kubescape", "limit": 1.0, "continue": "1"}}},
	{"list_sboms/limit_next_page_number_token", goldenCall{"list_sboms", map[string]any{"namespace": "kubescape", "limit": 1.0, "continue": 1.0}}},

	{"list_sbom_packages/default", goldenCall{"list_sbom_packages", map[string]any{"namespace": "kubescape", "sbom_name": "nginx-32fdf9"}}},
	{"list_sbom_packages/name", goldenCall{"list_sbom_packages", map[string]any{"namespace": "kubescape", "sbom_name": "nginx-32fdf9", "name": "NGINX"}}},
	{"list_sbom_packages/package_type", goldenCall{"list_sbom_packages", map[string]any{"namespace": "kubescape", "sbom_name": "nginx-32fdf9", "package_type": "java-archive"}}},
	{"list_sbom_packages/second_page", goldenCall{"list_sbom_packages", map[string]any{"namespace": "kubescape", "sbom_name": "nginx-32fdf9", "limit": 5, "offset": 5}}},
	{"list_sbom_packages/too_large", goldenCall{"list_sbom_packages", map[string]any{"namespace": "kubescape", "sbom_name": "redis-a1c3e5"}}},
	{"list_sbom_packages/not_found", goldenCall{"list_sbom_packages", map[string]any{"sbom_name": "nginx-32fdf9"}}},
	{"list_sbom_packages/forbidden", goldenCall{"list_sbom_packages", map[string]any{"namespace": restrictedNamespace, "sbom_name": "redis-a1c3e5"}}},
	{"list_sbom_packages/invalid_limit", goldenCall{"list_sbom_packages", map[string]any{"namespace": "kubescape", "sbom_name": "nginx-32fdf9", "limit": 501}}},

	{"list_configuration_security_scan_manifests/namespace", goldenCall{"list_configuration_security_scan_manifests", map[string]any{"namespace": "default"}}},
	{"list_configuration_security_scan_manifests/path_namespace", goldenCall{"list_configuration_security_scan_manifests", map[string]any{}}},
	{"list_configuration_security_scan_manifests/forbidden", goldenCall{"list_configuration_security_scan_manifests", map[string]any{"namespace": restrictedNamespace}}},
	{"list_configuration_security_scan_manifests/limit", goldenCall{"list_configuration_security_scan_manifests", map[string]any{"namespace": "default", "limit": 1.0}}},

	{"get_configuration_security_scan_manifest/default", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web"}}},
	{"get_configuration_security_scan_manifest/failed", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "status": "failed"}}},
	{"get_configuration_security_scan_manifest/failed_high", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "status": "failed", "min_severity": "High"}}},
	{"get_configuration_security_scan_manifest/not_found", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"manifest_name": "deployment-web"}}},
	{"get_configuration_security_scan_manifest/forbidden", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": restrictedNamespace, "manifest_name": "serviceaccount-default"}}},
	{"get_configuration_security_scan_manifest/invalid_status", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "status": "failed,excepted"}}},
	{"get_configuration_security_scan_manifest/invalid_severity", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "min_severity": "Negligible"}}},
	{"get_configuration_security_scan_manifest/summary", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "summary": true}}},
	{"get_configuration_security_scan_manifest/summary_failed_high", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "summary": true, "status": "failed", "min_severity": "High"}}},
	{"get_configuration_security_scan_manifest/summary_paged", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "summary": true, "limit": 2.0, "offset": 2.0}}},
	{"get_configuration_security_scan_manifest/control", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "control_id": "C-0016"}}},
	{"get_configuration_security_scan_manifest/control_paged", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "control_id": "c-0016", "limit": 1.0, "offset": 1.0}}},
	{"get_configuration_security_scan_manifest/control_not_found", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "control_id": "C-9999"}}},
	{"get_configuration_security_scan_manifest/control_with_status", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "control_id": "C-0016", "status": "failed"}}},
	{"get_configuration_security_scan_manifest/limit_without_control", goldenCall{"get_configuration_security_scan_manifest", map[string]any{"namespace": "default", "manifest_name": "deployment-web", "limit": 1.0}}},

	{"list_container_profiles/namespace", goldenCall{"list_container_profiles", map[string]any{"namespace": "kubescape"}}},
	{"list_container_profiles/path_namespace", goldenCall{"list_container_profiles", map[string]any{}}},
	{"list_container_profiles/forbidden", goldenCall{"list_container_profiles", map[string]any{"namespace": restrictedNamespace}}},
	{"list_container_profiles/limit", goldenCall{"list_container_profiles", map[string]any{"namespace": "kubescape", "limit": 1.0}}},

	{"get_container_profile/default", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape", "profile_name": "replicaset-operator-55df98fc6d"}}},
	{"get_container_profile/section_egress_paged", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape", "profile_name": "replicaset-operator-55df98fc6d", "section": "egress", "limit": 2.0, "offset": 2.0}}},
	{"get_container_profile/section_egress", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape", "profile_name": "replicaset-operator-55df98fc6d", "section": "egress"}}},
	{"get_container_profile/unknown_section", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape", "profile_name": "replicaset-operator-55df98fc6d", "section": "files"}}},
	{"get_container_profile/not_found", goldenCall{"get_container_profile", map[string]any{"profile_name": "replicaset-operator-55df98fc6d"}}},
	{"get_container_profile/forbidden", goldenCall{"get_container_profile", map[string]any{"namespace": restrictedNamespace, "profile_name": "replicaset-operator-55df98fc6d"}}},
	{"list_configuration_security_scan_summaries/default", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default"}}},
	{"list_configuration_security_scan_summaries/rbac", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "kubescape"}}},
	{"list_configuration_security_scan_summaries/high", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "min_severity": "High"}}},
	{"list_configuration_security_scan_summaries/critical_none", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "min_severity": "Critical"}}},
	{"list_configuration_security_scan_summaries/invalid_severity", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "min_severity": "Negligible"}}},
	{"list_configuration_security_scan_summaries/path_namespace", goldenCall{"list_configuration_security_scan_summaries", map[string]any{}}},
	{"list_configuration_security_scan_summaries/forbidden", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": restrictedNamespace}}},
	{"list_configuration_security_scan_summaries/limit", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "limit": 1.0}}},
	{"list_configuration_security_scan_summaries/limit_next_page", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "limit": 1.0, "continue": "1"}}},
	{"list_configuration_security_scan_summaries/limit_next_page_number_token", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "limit": 1.0, "continue": 1.0}}},
	{"list_configuration_security_scan_summaries/invalid_limit", goldenCall{"list_configuration_security_scan_summaries", map[string]any{"namespace": "default", "limit": 0.0}}},

	{"failing_resources_by_control/default", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default", "control_id": "C-0016"}}},
	{"failing_resources_by_control/lowercase_id", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default", "control_id": " c-0016 "}}},
	{"failing_resources_by_control/kind", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default", "control_id": "C-0016", "kind": "deployment"}}},
	{"failing_resources_by_control/kind_none", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default", "control_id": "C-0016", "kind": "Pod"}}},
	{"failing_resources_by_control/limit", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default", "control_id": "C-0016", "limit": 1.0}}},
	{"failing_resources_by_control/rbac", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "kubescape", "control_id": "C-0053"}}},
	{"failing_resources_by_control/not_in_namespace", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "kubescape", "control_id": "C-0016"}}},
	{"failing_resources_by_control/path_namespace", goldenCall{"failing_resources_by_control", map[string]any{"control_id": "C-0016"}}},
	{"failing_resources_by_control/forbidden", goldenCall{"failing_resources_by_control", map[string]any{"namespace": restrictedNamespace, "control_id": "C-0016"}}},
	{"failing_resources_by_control/no_control", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default"}}},
	{"failing_resources_by_control/invalid_limit", goldenCall{"failing_resources_by_control", map[string]any{"namespace": "default", "control_id": "C-0016", "limit": 501.0}}},
	{"get_container_profile/no_name", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape"}}},
	{"list_generated_network_policies/default", goldenCall{"list_generated_network_policies", map[string]any{"namespace": "kubescape"}}},
	{"list_generated_network_policies/path_namespace", goldenCall{"list_generated_network_policies", map[string]any{}}},
	{"list_generated_network_policies/forbidden", goldenCall{"list_generated_network_policies", map[string]any{"namespace": restrictedNamespace}}},
	{"list_generated_network_policies/invalid_limit", goldenCall{"list_generated_network_policies", map[string]any{"namespace": "kubescape", "limit": 501.0}}},
	{"get_generated_network_policy/default", goldenCall{"get_generated_network_policy", map[string]any{"namespace": "kubescape", "policy_name": "deployment-operator"}}},
	{"get_generated_network_policy/not_found", goldenCall{"get_generated_network_policy", map[string]any{"policy_name": "deployment-operator"}}},
	{"get_generated_network_policy/forbidden", goldenCall{"get_generated_network_policy", map[string]any{"namespace": restrictedNamespace, "policy_name": "deployment-operator"}}},
	{"get_generated_network_policy/no_name", goldenCall{"get_generated_network_policy", map[string]any{"namespace": "kubescape"}}},
	{"get_container_profile/container_without_section", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape", "profile_name": "replicaset-operator-55df98fc6d", "container": "operator"}}},
	{"get_container_profile/container_of_learned_profile", goldenCall{"get_container_profile", map[string]any{"namespace": "kubescape", "profile_name": "replicaset-operator-55df98fc6d", "section": "execs", "container": "operator"}}},
}

func goldenServer(t testing.TB, opts ...Option) *server.MCPServer {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "vulnerabilitymanifests.json"))
	require.NoError(t, err)
	var manifests []v1beta1.VulnerabilityManifest
	require.NoError(t, json.Unmarshal(b, &manifests))
	r := newMemReader(manifests...)
	b, err = os.ReadFile(filepath.Join("testdata", "sbomsyfts.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &r.sboms))
	b, err = os.ReadFile(filepath.Join("testdata", "workloadconfigurationscans.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &r.scans))
	b, err = os.ReadFile(filepath.Join("testdata", "workloadconfigurationscansummaries.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &r.summaries))
	b, err = os.ReadFile(filepath.Join("testdata", "containerprofiles.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &r.profiles))
	b, err = os.ReadFile(filepath.Join("testdata", "generatednetworkpolicies.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &r.policies))
	s := server.NewMCPServer("kubescape-storage", "v1beta1")
	Register(s, r, opts...)
	return s
}

// handle sends one JSON-RPC request to s and returns its result.
func handle(t testing.TB, s *server.MCPServer, method string, params any) json.RawMessage {
	t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(t, err)
	b, err := json.Marshal(s.HandleMessage(WithDefaultNamespace(context.Background(), goldenNamespace), msg))
	require.NoError(t, err)
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal(b, &resp))
	require.Nil(t, resp.Error, string(b))
	return resp.Result
}

// checkGolden compares got with testdata/golden/name.json, or writes it there
// with -update.
func checkGolden(t *testing.T, name string, got any) {
	t.Helper()
	b, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	path := filepath.Join("testdata", "golden", name+".json")
	if *update {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, append(b, '\n'), 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "run with -update to create it")
	assert.JSONEq(t, string(want), string(b))
}

func TestGoldenToolList(t *testing.T) {
	var result struct {
		Tools json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(handle(t, goldenServer(t), "tools/list", map[string]any{}), &result))
	checkGolden(t, "tools", result.Tools)
}

func TestGoldenToolCalls(t *testing.T) {
	s := goldenServer(t)
	for _, gc := range goldenCalls {
		t.Run(gc.file, func(t *testing.T) {
			var result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			}
			require.NoError(t, json.Unmarshal(handle(t, s, "tools/call", gc.call), &result))
			require.Len(t, result.Content, 1)
			text := []byte(result.Content[0].Text)
			require.True(t, json.Valid(text), "the tool answered with text that is not JSON: %s", text)
			checkGolden(t, gc.file, goldenResult{Call: gc.call, IsError: result.IsError, Response: text})
		})
	}
}
