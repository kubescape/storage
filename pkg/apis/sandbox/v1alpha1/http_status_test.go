package v1alpha1

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		Bypass:          []HTTPPodBypass{{Namespace: "agents", Pod: "agent-7c9d-k4m", Entries: 2, Names: 1, NamesResolved: 1, Destinations: 4}},
		FailOpenWindows: []HTTPFailOpenWindow{{OpenedAt: metav1.Date(2026, 9, 24, 8, 40, 0, 0, time.UTC), ClosedAt: ptr(metav1.Date(2026, 9, 24, 8, 40, 54, 0, time.UTC))}}}
	if report.Status == nil || report.Status.HTTP == nil {
		t.Fatal("no http block")
	}
	// Decoded times are local; compare them in UTC.
	for i := range report.Status.HTTP.FailOpenWindows {
		w := &report.Status.HTTP.FailOpenWindows[i]
		w.OpenedAt = metav1.NewTime(w.OpenedAt.UTC())
		if w.ClosedAt != nil {
			w.ClosedAt = ptr(metav1.NewTime(w.ClosedAt.UTC()))
		}
	}
	if !reflect.DeepEqual(*report.Status.HTTP, want) {
		t.Fatalf("http block = %+v", report.Status.HTTP)
	}
	c := report.DeepCopy()
	c.Status.HTTP.NeedRestart[0] = "changed"
	c.Status.HTTP.Gate = HTTPGateFailingOpen
	c.Status.HTTP.Bypass[0].Destinations = 9
	c.Status.HTTP.FailOpenWindows[0].ClosedAt.Time = time.Time{}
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
	if s.Bypass != nil || s.BypassDropped != 0 || s.FailOpenWindows != nil {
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

func ptr[T any](v T) *T { return &v }

// The window still open has no closedAt; a block without windows writes none.
func TestHTTPFailOpenWindowsJSON(t *testing.T) {
	opened := metav1.Date(2026, 12, 24, 14, 40, 0, 0, time.UTC)
	raw, err := json.Marshal(HTTPNodeStatus{Gate: HTTPGateFailingOpen, FailOpenWindows: []HTTPFailOpenWindow{
		{OpenedAt: opened, ClosedAt: ptr(metav1.NewTime(opened.Add(54 * time.Second)))}, {OpenedAt: metav1.NewTime(opened.Add(time.Minute))}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"boundPods":0,"preAttachBypass":0,"gate":"failing_open","nodeControllerDegraded":false,"failOpenWindows":[{"openedAt":"2026-12-24T14:40:00Z","closedAt":"2026-12-24T14:40:54Z"},{"openedAt":"2026-12-24T14:41:00Z"}]}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}
