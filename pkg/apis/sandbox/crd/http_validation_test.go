//go:build crdvalidation

package crd

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"
)

const httpBase = `apiVersion: kubescape.io/v1alpha1
kind: SandboxPolicy
metadata: {name: test, namespace: agents}
spec:
  selector: {podSelector: {}}
  containers: ["*"]
  mode: audit
`

func readExample(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../../../artifacts/sandboxpolicy/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The API server prunes before it validates. The example must come out of
// pruning exactly as written.
func TestKubernetesHTTPExample(t *testing.T) {
	data := readExample(t, "sandboxpolicy-http.example.yaml")
	object := decode(t, data)
	if errs := validate(t, Definitions()[0], object); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if !reflect.DeepEqual(object, decode(t, data)) {
		t.Fatal("pruning changed the example")
	}
	cluster := strings.Replace(data, "kind: SandboxPolicy", "kind: ClusterSandboxPolicy", 1)
	cluster = strings.Replace(cluster, "    podSelector:\n", "    namespaceSelector: {}\n    podSelector:\n", 1)
	clusterObject := decode(t, cluster)
	if errs := validate(t, Definitions()[1], clusterObject); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if !reflect.DeepEqual(clusterObject, decode(t, cluster)) {
		t.Fatal("pruning changed the cluster example")
	}
}

func TestKubernetesHTTPInvalid(t *testing.T) {
	const d = "default: {llm: deny, mcp: deny, other: audit}"
	for _, tc := range []struct{ name, http string }{
		{"except-on-allow", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: allow, except: [{target: {host: [x]}}]}]}"},
		{"empty-except-on-allow", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: allow, except: []}]}"},
		{"bad-on-unavailable", "{" + d + ", onUnavailable: maybe}"},
		{"bad-default-value", "{default: {llm: block, mcp: deny, other: audit}}"},
		{"default-missing-other", "{default: {llm: deny, mcp: deny}}"},
		{"missing-default", "{onUnavailable: allow}"},
		{"default-mode-off", "{" + d + ", defaultMode: {other: \"off\"}}"},
		{"default-mode-scalar", "{" + d + ", defaultMode: enforce}"},
		{"duplicate-rule-name", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny}, {name: a, target: {host: [x]}, action: allow}]}"},
		{"rule-without-name", "{" + d + ", rules: [{target: {host: [x]}, action: deny}]}"},
		{"empty-rule-name", "{" + d + ", rules: [{name: \"\", target: {host: [x]}, action: deny}]}"},
		{"rule-without-target", "{" + d + ", rules: [{name: a, action: deny}]}"},
		{"bad-action", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: audit}]}"},
		{"bad-rule-mode", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, mode: \"off\"}]}"},
		{"exception-with-empty-target", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{target: {}}]}]}"},
		{"exception-with-empty-llm", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{target: {llm: {}}}]}]}"},
		{"empty-exception", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{}]}]}"},
		{"lowercase-method", "{" + d + ", rules: [{name: a, target: {method: [post]}, action: deny}]}"},
		{"empty-method-list", "{" + d + ", rules: [{name: a, target: {method: []}, action: deny}]}"},
		{"relative-path", "{" + d + ", rules: [{name: a, target: {path: [login]}, action: deny}]}"},
		{"path-with-percent", "{" + d + ", rules: [{name: a, target: {path: [\"/a%2Fb\"]}, action: deny}]}"},
		{"path-with-query", "{" + d + ", rules: [{name: a, target: {path: [\"/a?b\"]}, action: deny}]}"},
		{"path-with-backslash", "{" + d + ", rules: [{name: a, target: {path: [\"/a\\\\b\"]}, action: deny}]}"},
		{"empty-path-entry", "{" + d + ", rules: [{name: a, target: {path: [\"\"]}, action: deny}]}"},
		{"empty-headers-list", "{" + d + ", rules: [{name: a, target: {headers: []}, action: deny}]}"},
		{"header-without-name", "{" + d + ", rules: [{name: a, target: {headers: [{value: [x]}]}, action: deny}]}"},
		{"pseudo-header-name", "{" + d + ", rules: [{name: a, target: {headers: [{name: \":path\", value: [\"*\"]}]}, action: deny}]}"},
		{"header-without-value", "{" + d + ", rules: [{name: a, target: {headers: [{name: x-a}]}, action: allow}]}"},
		{"misspelled-header-value", "{" + d + ", rules: [{name: a, target: {host: [x], headers: [{name: x-a, vaule: [y]}]}, action: allow}]}"},
		{"misspelled-exception-header-value", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{target: {headers: [{name: x-ci, vaule: [y]}]}}]}]}"},
		{"empty-header-value-list", "{" + d + ", rules: [{name: a, target: {headers: [{name: x-a, value: []}]}, action: deny}]}"},
		{"empty-header-value", "{" + d + ", rules: [{name: a, target: {headers: [{name: x-a, value: [\"\"]}]}, action: deny}]}"},
		{"exception-with-bad-path", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{target: {path: [login]}}]}]}"},
		{"exception-with-empty-headers", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{target: {headers: []}}]}]}"},
		{"rule-with-empty-mcp", "{" + d + ", rules: [{name: a, target: {mcp: {}}, action: allow}]}"},
		{"exception-with-empty-mcp", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{target: {mcp: {}}}]}]}"},
		{"empty-mcp-method-list", "{" + d + ", rules: [{name: a, target: {mcp: {method: []}}, action: deny}]}"},
		{"empty-mcp-server-entry", "{" + d + ", rules: [{name: a, target: {mcp: {server: [\"\"]}}, action: deny}]}"},
		{"unsupported-actor", "{" + d + ", rules: [{name: a, actor: {uid: [0]}, target: {host: [x]}, action: deny}]}"},
		{"unsupported-exception-actor", "{" + d + ", rules: [{name: a, target: {host: [x]}, action: deny, except: [{actor: {uid: [0]}, target: {host: [x]}}]}]}"},
		{"rule-with-empty-target", "{" + d + ", rules: [{name: a, target: {}, action: allow}]}"},
		{"rule-with-only-unknown-predicate", "{" + d + ", rules: [{name: a, target: {dnsName: [api.github.com]}, action: allow}]}"},
		{"rule-with-empty-llm", "{" + d + ", rules: [{name: a, target: {llm: {}}, action: allow}]}"},
		{"empty-target-list", "{" + d + ", rules: [{name: a, target: {host: []}, action: deny}]}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if errs := validate(t, Definitions()[0], decode(t, httpBase+"  http: "+tc.http+"\n")); len(errs) == 0 {
				t.Fatal("invalid http section accepted")
			}
		})
	}
}

// A decrypt list from an older writer is pruned: every host is decrypted now.
func TestKubernetesHTTPDecryptPruned(t *testing.T) {
	object := decode(t, httpBase+"  http: {default: {llm: deny, mcp: deny, other: audit}, decrypt: {exactHosts: [api.anthropic.com]}}\n")
	if errs := validate(t, Definitions()[0], object); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if _, ok := object["spec"].(map[string]any)["http"].(map[string]any)["decrypt"]; ok {
		t.Fatal("decrypt was not pruned")
	}
}

// Read-back compares spec hashes, so the server must not add fields.
func TestKubernetesHTTPNoDefaulting(t *testing.T) {
	data := httpBase + "  http: {default: {llm: allow, mcp: allow, other: allow}}\n"
	object := decode(t, data)
	if errs := validate(t, Definitions()[0], object); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if !reflect.DeepEqual(object, decode(t, data)) {
		t.Fatalf("validation changed the object: %v", object)
	}
	for _, s := range httpSection().Properties {
		assertNoDefault(t, s)
	}
}
func assertNoDefault(t *testing.T, s schema) {
	t.Helper()
	if s.Default != nil {
		t.Fatalf("http schema sets a default: %s", s.Default.Raw)
	}
	for _, p := range s.Properties {
		assertNoDefault(t, p)
	}
	if s.Items != nil && s.Items.Schema != nil {
		assertNoDefault(t, *s.Items.Schema)
	}
}

func TestKubernetesPolicyWithoutHTTPUnchanged(t *testing.T) {
	data := readExample(t, "sandboxpolicy.example.yaml")
	object := decode(t, data)
	if errs := validate(t, Definitions()[0], object); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if !reflect.DeepEqual(object, decode(t, data)) {
		t.Fatal("an object without http changed")
	}
	if _, ok := object["spec"].(map[string]any)["http"]; ok {
		t.Fatal("http key added")
	}
}

func TestKubernetesNodeStatusHTTP(t *testing.T) {
	definition := Definitions()[3]
	data := readExample(t, "sandboxpolicynodestatus.example.yaml")
	if errs := validate(t, definition, decode(t, data)); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	withHTTP := func(http any) map[string]any {
		object := decode(t, data)
		status := object["status"].(map[string]any)
		if http == nil {
			delete(status, "http")
		} else {
			status["http"] = http
		}
		return object
	}
	block := func(mutate func(map[string]any)) map[string]any {
		b := map[string]any{"boundPods": int64(1), "preAttachBypass": int64(0), "gate": "redirecting", "nodeControllerDegraded": false}
		mutate(b)
		return b
	}
	if errs := validate(t, definition, withHTTP(nil)); len(errs) != 0 {
		t.Fatalf("report without http rejected: %v", errs.ToAggregate())
	}
	for _, gate := range []string{"redirecting", "failing_open", "failing_closed", "not_bound"} {
		if errs := validate(t, definition, withHTTP(block(func(b map[string]any) { b["gate"] = gate }))); len(errs) != 0 {
			t.Fatalf("gate %s rejected: %v", gate, errs.ToAggregate())
		}
	}
	names := func(n int) []any {
		list := make([]any, n)
		for i := range list {
			list[i] = fmt.Sprintf("agents/pod-%d", i)
		}
		return list
	}
	if errs := validate(t, definition, withHTTP(block(func(b map[string]any) { b["needRestart"] = names(64) }))); len(errs) != 0 {
		t.Fatalf("64 pod names rejected: %v", errs.ToAggregate())
	}
	// A cluster policy's report spans namespaces: the same pod name in two of
	// them must not collide, and the longest legal entry must fit.
	sameName := block(func(b map[string]any) { b["needRestart"] = []any{"a/agent-0", "b/agent-0"} })
	if errs := validate(t, definition, withHTTP(sameName)); len(errs) != 0 {
		t.Fatalf("same pod name in two namespaces rejected: %v", errs.ToAggregate())
	}
	longest := block(func(b map[string]any) {
		b["needRestart"] = []any{strings.Repeat("n", 63) + "/" + strings.Repeat("p", 253)}
	})
	if errs := validate(t, definition, withHTTP(longest)); len(errs) != 0 {
		t.Fatalf("longest legal entry rejected: %v", errs.ToAggregate())
	}
	pod := func(i int) map[string]any {
		return map[string]any{"namespace": "agents", "pod": fmt.Sprintf("agent-%d", i), "entries": int64(2), "invalid": int64(0), "names": int64(1),
			"namesResolved": int64(1), "destinations": int64(3), "destinationsDropped": int64(0), "forgedAnswers": int64(0)}
	}
	bypass := func(n int, mutate func(map[string]any)) func(map[string]any) {
		return func(b map[string]any) {
			list := make([]any, n)
			for i := range list {
				list[i] = pod(i)
			}
			if mutate != nil {
				mutate(list[0].(map[string]any))
			}
			b["bypass"], b["bypassDropped"] = list, int64(0)
		}
	}
	windows := func(n int) []any {
		list := make([]any, n)
		for i := range list {
			list[i] = map[string]any{"openedAt": fmt.Sprintf("2026-12-24T14:%02d:00Z", i), "closedAt": fmt.Sprintf("2026-12-24T14:%02d:30Z", i)}
		}
		return list
	}
	for name, mutate := range map[string]func(map[string]any){
		"bypass at cap":       bypass(64, nil),
		"empty bypass":        bypass(0, nil),
		"names off":           bypass(1, func(p map[string]any) { p["namesOff"] = strings.Repeat("x", 128); p["namesResolved"] = int64(0) }),
		"same pod name twice": func(b map[string]any) { o := pod(0); o["namespace"] = "other"; b["bypass"] = []any{pod(0), o} },
		"dropped only":        func(b map[string]any) { b["bypassDropped"] = int64(3) },
		"dotted pod name":     bypass(1, func(p map[string]any) { p["pod"] = "agent.v2-0" }),
		"windows at cap":      func(b map[string]any) { b["failOpenWindows"] = windows(8) },
		"open window": func(b map[string]any) {
			b["failOpenWindows"] = []any{map[string]any{"openedAt": "2026-12-24T14:40:00Z"}}
		},
		"no windows": func(b map[string]any) { b["failOpenWindows"] = []any{} },
		"close before open": func(b map[string]any) {
			b["failOpenWindows"] = []any{map[string]any{"openedAt": "2026-12-24T14:40:00Z", "closedAt": "2026-12-24T14:39:00Z"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if errs := validate(t, definition, withHTTP(block(mutate))); len(errs) != 0 {
				t.Fatalf("valid bypass rejected: %v", errs.ToAggregate())
			}
		})
	}
	for name, mutate := range map[string]func(map[string]any){
		"windows over cap": func(b map[string]any) { b["failOpenWindows"] = windows(9) },
		"window without open": func(b map[string]any) {
			b["failOpenWindows"] = []any{map[string]any{"closedAt": "2026-12-24T14:40:00Z"}}
		},
		"window not a time":    func(b map[string]any) { b["failOpenWindows"] = []any{map[string]any{"openedAt": "yesterday"}} },
		"bypass over cap":      bypass(65, nil),
		"duplicate bypass pod": func(b map[string]any) { b["bypass"] = []any{pod(0), pod(0)} },
		"bypass without pod":   bypass(1, func(p map[string]any) { delete(p, "pod") }),
		"bypass without count": bypass(1, func(p map[string]any) { delete(p, "destinations") }),
		"negative bypass dest": bypass(1, func(p map[string]any) { p["destinationsDropped"] = int64(-1) }),
		"resolved over names":  bypass(1, func(p map[string]any) { p["namesResolved"] = int64(2) }),
		"long names off":       bypass(1, func(p map[string]any) { p["namesOff"] = strings.Repeat("x", 129) }),
		"uppercase pod":        bypass(1, func(p map[string]any) { p["pod"] = "Agent-0" }),
		"namespace with slash": bypass(1, func(p map[string]any) { p["namespace"] = "a/b" }),
		"long bypass ns":       bypass(1, func(p map[string]any) { p["namespace"] = strings.Repeat("n", 64) }),
		"long bypass pod":      bypass(1, func(p map[string]any) { p["pod"] = strings.Repeat("p", 254) }),
		"negative dropped":     func(b map[string]any) { b["bypassDropped"] = int64(-1) },
		"unknown gate":         func(b map[string]any) { b["gate"] = "open" },
		"missing gate":         func(b map[string]any) { delete(b, "gate") },
		"missing boundPods":    func(b map[string]any) { delete(b, "boundPods") },
		"missing degraded":     func(b map[string]any) { delete(b, "nodeControllerDegraded") },
		"negative count":       func(b map[string]any) { b["boundPods"] = int64(-1) },
		"negative bypass":      func(b map[string]any) { b["preAttachBypass"] = int64(-1) },
		"too many names":       func(b map[string]any) { b["needRestart"] = names(65) },
		"duplicate name":       func(b map[string]any) { b["needRestart"] = []any{"agents/a", "agents/a"} },
		"long pod name":        func(b map[string]any) { b["needRestart"] = []any{"agents/" + strings.Repeat("p", 254)} },
		"long namespace":       func(b map[string]any) { b["needRestart"] = []any{strings.Repeat("n", 64) + "/a"} },
		"empty name":           func(b map[string]any) { b["needRestart"] = []any{""} },
		"bare pod name":        func(b map[string]any) { b["needRestart"] = []any{"agent-0"} },
		"empty namespace":      func(b map[string]any) { b["needRestart"] = []any{"/agent-0"} },
		"empty pod":            func(b map[string]any) { b["needRestart"] = []any{"agents/"} },
		"two slashes":          func(b map[string]any) { b["needRestart"] = []any{"a/b/c"} },
	} {
		t.Run(name, func(t *testing.T) {
			if errs := validate(t, definition, withHTTP(block(mutate))); len(errs) == 0 {
				t.Fatal("invalid http status accepted")
			}
		})
	}
}

func TestSandboxGatewayNodeStatusDefinition(t *testing.T) {
	definitions := Definitions()
	if len(definitions) != 5 {
		t.Fatalf("want 5 definitions, got %d", len(definitions))
	}
	d := definitions[4]
	if d.Name != "sandboxgatewaynodestatuses.kubescape.io" || d.Spec.Names.Kind != "SandboxGatewayNodeStatus" || d.Spec.Names.Plural != "sandboxgatewaynodestatuses" ||
		d.Spec.Names.Singular != "sandboxgatewaynodestatus" || d.Spec.Scope != "Cluster" || d.Spec.Versions[0].Subresources == nil || d.Spec.Versions[0].Subresources.Status == nil {
		t.Fatalf("wrong identity: %+v", d.Spec.Names)
	}
	root := d.Spec.Versions[0].Schema.OpenAPIV3Schema
	if _, ok := root.Properties["spec"]; ok || len(root.Required) != 0 {
		t.Fatalf("the kind has no spec; required = %v", root.Required)
	}
	for i, kind := range []string{"SandboxPolicy", "ClusterSandboxPolicy", "SandboxPolicyClasses", "SandboxPolicyNodeStatus"} {
		if definitions[i].Spec.Names.Kind != kind {
			t.Fatalf("definition %d is %s, want %s", i, definitions[i].Spec.Names.Kind, kind)
		}
	}
}

func TestKubernetesGatewayNodeStatus(t *testing.T) {
	definition := Definitions()[4]
	data := readExample(t, "sandboxgatewaynodestatus.example.yaml")
	object := decode(t, data)
	if errs := validate(t, definition, object); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if !reflect.DeepEqual(object, decode(t, data)) {
		t.Fatal("pruning changed the example")
	}
	status := func(mutate func(map[string]any)) map[string]any {
		o := decode(t, data)
		mutate(o["status"].(map[string]any))
		return o
	}
	for name, o := range map[string]map[string]any{
		// The writer creates the object empty, then updates its status.
		"metadata only":          decode(t, "apiVersion: kubescape.io/v1alpha1\nkind: SandboxGatewayNodeStatus\nmetadata: {name: node-1}\n"),
		"evaluator unavailable":  status(func(s map[string]any) { s["processor"] = map[string]any{"up": false, "evaluator": "unavailable"} }),
		"envoy down, no version": status(func(s map[string]any) { s["envoy"] = map[string]any{"up": false} }),
		"no decryptValidUntil":   status(func(s map[string]any) { delete(s, "decryptValidUntil") }),
		// Writers from before the failure reports send neither field.
		"no failures":      status(func(s map[string]any) { delete(s, "failures"); delete(s, "failuresDropped") }),
		"empty failures":   status(func(s map[string]any) { s["failures"] = []any{} }),
		"unknown kind":     status(func(s map[string]any) { failure(s)["kind"] = "some_new_kind" }),
		"failures at cap":  status(func(s map[string]any) { s["failures"] = failures(s, 64) }),
		"ipv6 destination": status(func(s map[string]any) { failure(s)["host"] = "[fd30::30]:443" }),
	} {
		t.Run(name, func(t *testing.T) {
			if errs := validate(t, definition, o); len(errs) != 0 {
				t.Fatal(errs.ToAggregate())
			}
		})
	}
	for name, mutate := range map[string]func(map[string]any){
		"unknown evaluator":    func(s map[string]any) { s["processor"].(map[string]any)["evaluator"] = "maybe" },
		"missing evaluator":    func(s map[string]any) { delete(s["processor"].(map[string]any), "evaluator") },
		"missing envoy up":     func(s map[string]any) { delete(s["envoy"].(map[string]any), "up") },
		"negative name count":  func(s map[string]any) { s["names"].(map[string]any)["minted"] = int64(-1) },
		"missing name cap":     func(s map[string]any) { delete(s["names"].(map[string]any), "cap") },
		"missing controller":   func(s map[string]any) { delete(s, "nodeController") },
		"missing rate limited": func(s map[string]any) { delete(s, "mintRateLimited") },
		"missing over cap":     func(s map[string]any) { delete(s, "refusedOverCap") },
		"missing observedAt":   func(s map[string]any) { delete(s, "observedAt") },
		"missing overloaded":   func(s map[string]any) { delete(s, "overloaded") },
		"negative counter":     func(s map[string]any) { s["degradedDecisions"] = int64(-1) },
		"bad timestamp":        func(s map[string]any) { s["decryptValidUntil"] = "tomorrow" },
		"failures over cap":    func(s map[string]any) { s["failures"] = failures(s, 65) },
		"zero failure count":   func(s map[string]any) { failure(s)["count"] = int64(0) },
		"failure without pod":  func(s map[string]any) { delete(failure(s), "pod") },
		"failure without kind": func(s map[string]any) { delete(failure(s), "kind") },
		"kind with spaces":     func(s map[string]any) { failure(s)["kind"] = "handshake failed" },
		"empty host":           func(s map[string]any) { failure(s)["host"] = "" },
		"host too long":        func(s map[string]any) { failure(s)["host"] = strings.Repeat("a", 254) },
		"bad lastSeen":         func(s map[string]any) { failure(s)["lastSeen"] = "now" },
		"negative dropped":     func(s map[string]any) { s["failuresDropped"] = int64(-1) },
	} {
		t.Run(name, func(t *testing.T) {
			if errs := validate(t, definition, status(mutate)); len(errs) == 0 {
				t.Fatal("invalid gateway status accepted")
			}
		})
	}
	withSpec := decode(t, data)
	withSpec["spec"] = map[string]any{"x": int64(1)}
	if errs := validate(t, definition, withSpec); len(errs) != 0 {
		t.Fatal(errs.ToAggregate())
	}
	if _, ok := withSpec["spec"]; ok {
		t.Fatal("an unknown spec must be pruned")
	}
}

// failure returns the example's first failure.
func failure(s map[string]any) map[string]any { return s["failures"].([]any)[0].(map[string]any) }

// failures returns n copies of the example's first failure.
func failures(s map[string]any, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = maps.Clone(failure(s))
	}
	return out
}
