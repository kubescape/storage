package tools

import (
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A summary without controls, labels or a WLID, such as one written by hand,
// gives an entry with empty lists instead of nulls, and no name.
func TestConfigurationScanSummaryEntriesOfAnEmptySummary(t *testing.T) {
	items := []v1beta1.WorkloadConfigurationScanSummary{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bare"}}}
	got := configurationScanSummaryEntries(items, severityUnknown)
	assert.Equal(t, []configurationScanSummaryEntry{{
		Namespace: "default", ManifestName: "bare",
		FailedControls: []configurationScanFailedEntry{}, StatusCounts: map[string]int{},
	}}, got)
	assert.Empty(t, configurationScanSummaryEntries(items, severityHigh), "no failed control at or above High")
}

// Statuses are counted ignoring case; a failed control with an unknown
// severity is listed, but not once min_severity is set.
func TestConfigurationScanSummaryEntriesStatusesAndUnknownSeverity(t *testing.T) {
	items := []v1beta1.WorkloadConfigurationScanSummary{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "deployment-web"},
		Spec: v1beta1.WorkloadConfigurationScanSummarySpec{Controls: map[string]v1beta1.ScannedControlSummary{
			"C-0001": {Status: v1beta1.ScannedControlStatus{Status: "Failed"}, Severity: v1beta1.ControlSeverity{Severity: ""}},
			"C-0002": {Status: v1beta1.ScannedControlStatus{Status: "failed"}, Severity: v1beta1.ControlSeverity{Severity: "Low"}},
			"C-0003": {Status: v1beta1.ScannedControlStatus{Status: "passed"}, Severity: v1beta1.ControlSeverity{Severity: "High"}},
		}},
	}}
	got := configurationScanSummaryEntries(items, severityUnknown)
	assert.Equal(t, map[string]int{"failed": 2, "passed": 1}, got[0].StatusCounts)
	assert.Equal(t, []configurationScanFailedEntry{{ID: "C-0002", Severity: "Low"}, {ID: "C-0001", Severity: ""}}, got[0].FailedControls)
	got = configurationScanSummaryEntries(items, severityLow)
	assert.Equal(t, []configurationScanFailedEntry{{ID: "C-0002", Severity: "Low"}}, got[0].FailedControls)
}

func TestResourceNameFromWlid(t *testing.T) {
	for _, tc := range []struct {
		wlid, kind, name string
		ok               bool
	}{
		{"wlid://cluster-kind/namespace-default/deployment-web", "Deployment", "web", true},
		{"wlid://cluster-a/b/namespace-default/daemonset-node-agent", "DaemonSet", "node-agent", true},
		// RBAC summaries carry the binding's WLID.
		{"wlid://cluster-kind/namespace-/clusterrolebinding-bind", "ServiceAccount", "", false},
		{"wlid://cluster-kind/namespace-default/deployment-", "Deployment", "", false},
		{"", "Deployment", "", false},
		{"wlid://cluster-kind/namespace-default/deployment-web", "", "", false},
	} {
		name, ok := resourceNameFromWlid(tc.wlid, tc.kind)
		assert.Equal(t, tc.ok, ok, tc.wlid)
		assert.Equal(t, tc.name, name, tc.wlid)
	}
}
