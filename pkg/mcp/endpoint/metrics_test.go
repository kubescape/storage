package endpoint

import (
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/component-base/metrics/testutil"
)

func TestToolCallsAreCounted(t *testing.T) {
	const tool = "list_vulnerability_manifests"
	count := func(result string) float64 {
		t.Helper()
		v, err := testutil.GetCounterMetricValue(metrics.MCPToolCallsTotal.WithLabelValues(tool, result))
		require.NoError(t, err)
		return v
	}
	observed := func() uint64 {
		t.Helper()
		n, err := testutil.GetHistogramMetricCount(metrics.MCPToolCallDuration.WithLabelValues(tool))
		require.NoError(t, err)
		return n
	}
	ok, denied, calls := count("ok"), count("RBAC_DENIED"), observed()

	te := newTestEndpoint(t, "kubescape")
	cert := te.frontCA.clientCert(t, frontProxyName)
	_, isError := toolResult(t, te.call(t, "kagent", cert, agent, toolCall(`{"namespace":"kubescape"}`)))
	require.False(t, isError)
	_, isError = toolResult(t, te.call(t, "kagent", cert, agent, toolCall(`{}`)))
	require.True(t, isError)

	assert.Equal(t, ok+1, count("ok"))
	assert.Equal(t, denied+1, count("RBAC_DENIED"))
	assert.Equal(t, calls+2, observed())
	size, err := testutil.GetHistogramMetricCount(metrics.MCPToolResponseBytes.WithLabelValues(tool))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, size, uint64(2))
}

func TestAccessChecksAreCounted(t *testing.T) {
	count := func(decision string) float64 {
		t.Helper()
		v, err := testutil.GetCounterMetricValue(metrics.MCPAccessChecksTotal.WithLabelValues(decision, "hit"))
		require.NoError(t, err)
		return v
	}
	allowed, denied := count("allowed"), count("denied")

	te := newTestEndpoint(t, "kubescape")
	cert := te.frontCA.clientCert(t, frontProxyName)
	_, isError := toolResult(t, te.call(t, "kagent", cert, agent, toolCall(`{"namespace":"kubescape"}`)))
	require.False(t, isError)
	_, isError = toolResult(t, te.call(t, "kagent", cert, agent, toolCall(`{"namespace":"team-a"}`)))
	require.True(t, isError)

	assert.Equal(t, allowed+1, count("allowed"))
	assert.Equal(t, denied+1, count("denied"))
}

func TestTruncatedAnswersAreCounted(t *testing.T) {
	truncated := func(tool string) float64 {
		t.Helper()
		v, err := testutil.GetCounterMetricValue(metrics.MCPToolTruncatedTotal.WithLabelValues(tool))
		require.NoError(t, err)
		return v
	}
	const entries, sboms = "list_vulnerabilities_in_manifest", "list_sboms"
	entriesBefore, sbomsBefore := truncated(entries), truncated(sboms)

	te := newTestEndpoint(t, "kubescape")
	second := te.sboms.items[0]
	second.Name = "redis-7"
	te.sboms.items = append(te.sboms.items, second)
	te.lister.items[0].Spec.Payload.Matches = append(te.lister.items[0].Spec.Payload.Matches, softwarecomposition.Match{
		Vulnerability: softwarecomposition.Vulnerability{VulnerabilityMetadata: softwarecomposition.VulnerabilityMetadata{ID: "CVE-2026-1000", Severity: "High"}},
		Artifact:      softwarecomposition.GrypePackage{Name: "libc6", Version: "2.31", Type: "deb"},
	})

	for _, c := range []struct{ tool, args string }{
		{entries, `{"namespace":"kubescape","manifest_name":"nginx-1.21","limit":1}`}, // truncated: true
		{entries, `{"namespace":"kubescape","manifest_name":"nginx-1.21"}`},           // whole answer
		{entries, `{"namespace":"kubescape","manifest_name":"nginx-1.21","limit":0}`}, // error
		{sboms, `{"namespace":"kubescape","limit":1}`},                                // continue token
		{sboms, `{"namespace":"kubescape","limit":1,"continue":"1"}`},                 // last page
		{sboms, `{"namespace":"team-a","limit":1}`},                                   // RBAC_DENIED
	} {
		_, _ = callTool(t, te, c.tool, c.args)
	}

	assert.Equal(t, entriesBefore+1, truncated(entries))
	assert.Equal(t, sbomsBefore+1, truncated(sboms))
}
