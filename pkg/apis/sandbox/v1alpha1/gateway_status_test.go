package v1alpha1

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

func TestSandboxGatewayNodeStatusScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"SandboxGatewayNodeStatus", "SandboxGatewayNodeStatusList"} {
		if !scheme.Recognizes(SchemeGroupVersion.WithKind(kind)) {
			t.Fatalf("%s is not registered", kind)
		}
	}
}

func TestSandboxGatewayNodeStatusExampleRoundTripAndDeepCopy(t *testing.T) {
	data, err := os.ReadFile(exampleDir + "sandboxgatewaynodestatus.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var report SandboxGatewayNodeStatus
	if err = yaml.UnmarshalStrict(data, &report); err != nil {
		t.Fatal(err)
	}
	s := report.Status
	if s == nil || !s.Envoy.Up || s.Envoy.Version != "1.40.2" || !s.Processor.Up || s.Processor.Evaluator != GatewayEvaluatorAvailable ||
		!s.NodeController.Up || s.Names != (GatewayNameCounts{Cached: 15, Minted: 42, Cap: 10000}) ||
		s.DecryptValidUntil == nil || s.ObservedAt.IsZero() {
		t.Fatalf("status = %+v", s)
	}
	if len(s.Failures) != 1 || s.Failures[0].Kind != GatewayFailureHandshake || s.Failures[0].Count != 12 || s.Failures[0].Host != "api.example.com" ||
		s.Failures[0].FirstSeen.After(s.Failures[0].LastSeen.Time) {
		t.Fatalf("failures = %+v", s.Failures)
	}
	var authored, after map[string]any
	if err = yaml.Unmarshal(data, &authored); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &after); err != nil {
		t.Fatal(err)
	}
	// False and zero are facts about the node, so they are written, not omitted.
	if !reflect.DeepEqual(authored["status"], after["status"]) {
		t.Fatalf("status changed in a round trip:\nwant %v\ngot  %v", authored["status"], after["status"])
	}
	if _, ok := after["spec"]; ok {
		t.Fatal("the kind has no spec")
	}
	c := report.DeepCopy()
	*c.Status.DecryptValidUntil = c.Status.ObservedAt
	if s.DecryptValidUntil.Equal(&s.ObservedAt) {
		t.Fatal("deep copy shares memory with the original")
	}
	c.Status.Failures[0].LastSeen = c.Status.ObservedAt
	if s.Failures[0].LastSeen.Equal(&s.ObservedAt) {
		t.Fatal("deep copy shares the failures with the original")
	}
	if GatewayEvaluatorUnavailable != "unavailable" {
		t.Fatalf("evaluator constant %q", GatewayEvaluatorUnavailable)
	}
}

func TestGatewayFailureKinds(t *testing.T) {
	for kind, want := range map[GatewayFailureKind]string{
		GatewayFailureHandshake: "handshake_failed", GatewayFailureClosedWithoutRequest: "closed_without_request",
		GatewayFailureNotHTTP: "not_http_over_tls", GatewayFailureUpstreamTLS: "upstream_tls_failed", GatewayFailureRefusedName: "refused_name",
	} {
		if string(kind) != want {
			t.Fatalf("kind %q, want %q", kind, want)
		}
	}
}

// An older writer sends no failures, and a status without them still decodes.
func TestGatewayNodeStatusWithoutFailures(t *testing.T) {
	var s GatewayNodeStatus
	if err := json.Unmarshal([]byte(`{"envoy":{"up":true},"processor":{"up":true,"evaluator":"available"},"nodeController":{"up":true},"overloaded":false,"names":{"cached":0,"minted":0,"cap":1},"mintRateLimited":0,"refusedOverCap":0,"degradedDecisions":0,"observedAt":"2026-11-22T09:12:03Z"}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Failures != nil || s.FailuresDropped != 0 {
		t.Fatalf("status = %+v", s)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["failures"]; ok {
		t.Fatal("an empty list must be omitted")
	}
	if v, ok := out["failuresDropped"]; !ok || v != float64(0) {
		t.Fatalf("failuresDropped = %v, %v; zero is written", v, ok)
	}
}
