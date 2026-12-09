package v1alpha1

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestNodeStatusHTTPBlockRoundTripAndDeepCopy(t *testing.T) {
	data, err := os.ReadFile(exampleDir + "sandboxpolicynodestatus.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var report SandboxPolicyNodeStatus
	if err = yaml.UnmarshalStrict(data, &report); err != nil {
		t.Fatal(err)
	}
	want := HTTPNodeStatus{BoundPods: 3, PreAttachBypass: 1, NeedRestart: []string{"agents/agent-7c9d-x2x"}, Gate: HTTPGateRedirecting,
		Bypass: []HTTPPodBypass{{Namespace: "agents", Pod: "agent-7c9d-k4m", Entries: 2, Names: 1, NamesResolved: 1, Destinations: 4}}}
	if report.Status == nil || report.Status.HTTP == nil || !reflect.DeepEqual(*report.Status.HTTP, want) {
		t.Fatalf("http block = %+v", report.Status.HTTP)
	}
	c := report.DeepCopy()
	c.Status.HTTP.NeedRestart[0] = "changed"
	c.Status.HTTP.Gate = HTTPGateFailingOpen
	c.Status.HTTP.Bypass[0].Destinations = 9
	if !reflect.DeepEqual(*report.Status.HTTP, want) {
		t.Fatal("deep copy shares the http block")
	}
	for gate, value := range map[HTTPGate]string{HTTPGateRedirecting: "redirecting", HTTPGateFailingOpen: "failing_open", HTTPGateFailingClosed: "failing_closed", HTTPGateNotBound: "not_bound"} {
		if string(gate) != value {
			t.Fatalf("gate constant %q, want %q", gate, value)
		}
	}
	out, err := yaml.Marshal(HTTPNodeStatus{Gate: HTTPGateNotBound})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "boundPods: 0\ngate: not_bound\nnodeControllerDegraded: false\npreAttachBypass: 0\n" {
		t.Fatalf("zero values must be written, got:\n%s", got)
	}
}

// An older writer sends no bypass list, and a block without it still decodes and stays without it.
func TestHTTPNodeStatusWithoutBypass(t *testing.T) {
	var s HTTPNodeStatus
	if err := json.Unmarshal([]byte(`{"boundPods":1,"preAttachBypass":0,"gate":"redirecting","nodeControllerDegraded":false}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Bypass != nil || s.BypassDropped != 0 {
		t.Fatalf("status = %+v", s)
	}
	raw, err := json.Marshal(HTTPNodeStatus{Gate: HTTPGateRedirecting, Bypass: []HTTPPodBypass{{Namespace: "a", Pod: "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"boundPods":0,"preAttachBypass":0,"gate":"redirecting","nodeControllerDegraded":false,"bypass":[{"namespace":"a","pod":"b","entries":0,"invalid":0,"names":0,"namesResolved":0,"destinations":0,"destinationsDropped":0,"forgedAnswers":0}]}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}
