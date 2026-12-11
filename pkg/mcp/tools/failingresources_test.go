package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// pagedSummaries serves summaries a page of pageSize at a time, with the
// index of the next one as the continue token, as storage's row cursor does.
// beforePage, if set, runs before each page is served, to change the data
// between pages.
type pagedSummaries struct {
	items      []v1beta1.WorkloadConfigurationScanSummary
	pageSize   int
	failOnPage int
	pages      int
	beforePage func(page int, p *pagedSummaries)
}

func (p *pagedSummaries) ListWorkloadConfigurationScanSummaries(_ context.Context, _ string, opts metav1.ListOptions) (*v1beta1.WorkloadConfigurationScanSummaryList, error) {
	p.pages++
	if opts.ResourceVersion != softwarecomposition.ResourceVersionFullSpec {
		return nil, errors.New("listed without the full spec")
	}
	if p.beforePage != nil {
		p.beforePage(p.pages, p)
	}
	if p.pages == p.failOnPage {
		return nil, errors.New("storage unavailable")
	}
	start := 0
	if opts.Continue != "" {
		start, _ = strconv.Atoi(opts.Continue)
	}
	size := p.pageSize
	if opts.Limit > 0 && int(opts.Limit) < size {
		size = int(opts.Limit)
	}
	end := min(start+size, len(p.items))
	out := &v1beta1.WorkloadConfigurationScanSummaryList{Items: append([]v1beta1.WorkloadConfigurationScanSummary(nil), p.items[start:end]...)}
	if end < len(p.items) {
		out.Continue = strconv.Itoa(end)
	}
	return out, nil
}

func controlSummary(kind, name string, controls map[string]v1beta1.ScannedControlSummary) v1beta1.WorkloadConfigurationScanSummary {
	return v1beta1.WorkloadConfigurationScanSummary{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "prod",
			Name:      strings.ToLower(kind) + "-" + name,
			Labels: map[string]string{
				helpersv1.RelatedKindMetadataKey:      kind,
				helpersv1.RelatedNameMetadataKey:      name,
				helpersv1.RelatedNamespaceMetadataKey: "prod",
			},
			Annotations: map[string]string{helpersv1.WlidMetadataKey: "wlid://cluster-c/namespace-prod/" + strings.ToLower(kind) + "-" + name},
		},
		Spec: v1beta1.WorkloadConfigurationScanSummarySpec{Controls: controls},
	}
}

func control(id, status, severity string) map[string]v1beta1.ScannedControlSummary {
	return map[string]v1beta1.ScannedControlSummary{id: {
		ControlID: id,
		Severity:  v1beta1.ControlSeverity{Severity: severity},
		Status:    v1beta1.ScannedControlStatus{Status: status},
	}}
}

func callFailingResources(t *testing.T, r ConfigurationScanSummaryReader, args map[string]any) (failingResourcesResult, *mcp.CallToolResult) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = "failing_resources_by_control"
	req.Params.Arguments = args
	res, err := failingResourcesByControl(r)(context.Background(), req)
	require.NoError(t, err)
	var out failingResourcesResult
	if !res.IsError {
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
	}
	return out, res
}

// Every page is read: the counts cover every summary, not the first page.
func TestFailingResourcesReadsEveryPage(t *testing.T) {
	r := &pagedSummaries{pageSize: 100}
	for i := range 250 {
		status := "passed"
		if i%5 == 0 {
			status = "failed"
		}
		r.items = append(r.items, controlSummary("Deployment", fmt.Sprintf("app-%03d", i), control("C-0016", status, "Medium")))
	}
	out, res := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016"})
	require.False(t, res.IsError, resultText(t, res))
	assert.Equal(t, 3, r.pages)
	assert.Equal(t, 250, out.Counts.Scanned)
	assert.Equal(t, map[string]int{"failed": 50, "passed": 200}, out.Counts.ByStatus)
	assert.Equal(t, 50, out.Total)
	assert.Equal(t, 50, out.Returned)
	assert.False(t, out.Truncated)
	assert.Equal(t, "app-000", out.Resources[0].Name)
	assert.Equal(t, "app-245", out.Resources[49].Name)
}

// A truncated answer over several kinds says how many each kind would leave;
// the counts stay over every kind when kind is given.
func TestFailingResourcesNarrowWithKind(t *testing.T) {
	r := &pagedSummaries{pageSize: 100}
	for i := range 3 {
		r.items = append(r.items, controlSummary("Deployment", fmt.Sprintf("d%d", i), control("C-0016", "failed", "Medium")))
	}
	r.items = append(r.items,
		controlSummary("StatefulSet", "db", control("C-0016", "failed", "Medium")),
		controlSummary("DaemonSet", "agent", control("C-0016", "passed", "Medium")),
		controlSummary("CronJob", "nightly", control("C-0017", "failed", "High")),
	)
	out, _ := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016", "limit": 2.0})
	assert.True(t, out.Truncated)
	assert.Equal(t, 4, out.Total)
	assert.Equal(t, 2, out.Returned)
	assert.Equal(t, 5, out.Counts.Scanned, "the CronJob's summary does not include C-0016")
	require.NotNil(t, out.NarrowWith)
	assert.Equal(t, map[string]int{"Deployment": 3, "StatefulSet": 1}, out.NarrowWith.Kind)

	r.pages = 0
	out, _ = callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016", "kind": "statefulset"})
	assert.False(t, out.Truncated)
	assert.Nil(t, out.NarrowWith)
	assert.Equal(t, 1, out.Total)
	assert.Equal(t, "db", out.Resources[0].Name)
	assert.Equal(t, map[string]int{"Deployment": 3, "StatefulSet": 1}, out.Counts.FailedByKind)

	// Truncated within one kind: nothing to narrow with.
	r.pages = 0
	out, _ = callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016", "kind": "Deployment", "limit": 1.0})
	assert.True(t, out.Truncated)
	assert.Nil(t, out.NarrowWith)
}

// A summary rewritten while the pages are read gets a new row, so storage
// serves it again on a later page. It is counted once, with what it says last.
func TestFailingResourcesCountsARewrittenSummaryOnce(t *testing.T) {
	r := &pagedSummaries{pageSize: 2}
	r.items = []v1beta1.WorkloadConfigurationScanSummary{
		controlSummary("Deployment", "a", control("C-0016", "failed", "Medium")),
		controlSummary("Deployment", "b", control("C-0016", "failed", "Medium")),
		controlSummary("Deployment", "c", control("C-0016", "failed", "Medium")),
	}
	r.beforePage = func(page int, p *pagedSummaries) {
		if page == 2 {
			// a was fixed and rescanned: its new row comes after c.
			p.items = append(p.items, controlSummary("Deployment", "a", control("C-0016", "passed", "Medium")))
		}
	}
	out, _ := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016"})
	assert.Equal(t, 3, out.Counts.Scanned)
	assert.Equal(t, map[string]int{"failed": 2, "passed": 1}, out.Counts.ByStatus)
	assert.Equal(t, 2, out.Total)

	// The same summary rescanned without the control (another framework):
	// it is no longer counted.
	r = &pagedSummaries{pageSize: 1, items: []v1beta1.WorkloadConfigurationScanSummary{
		controlSummary("Deployment", "a", control("C-0016", "failed", "Medium")),
		controlSummary("Deployment", "b", control("C-0016", "failed", "Medium")),
	}}
	r.beforePage = func(page int, p *pagedSummaries) {
		if page == 2 {
			p.items = append(p.items, controlSummary("Deployment", "a", control("C-0017", "failed", "High")))
		}
	}
	out, _ = callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016"})
	assert.Equal(t, 1, out.Counts.Scanned)
	assert.Equal(t, "b", out.Resources[0].Name)
}

// A reader that lists every namespace for an empty namespace, as kubescape
// mcpserver's does, returns summaries of the same name from several
// namespaces: each is its own resource.
func TestFailingResourcesKeepsSummariesOfTheSameNameInOtherNamespacesApart(t *testing.T) {
	inProd := controlSummary("Deployment", "web", control("C-0016", "failed", "Medium"))
	inStaging := controlSummary("Deployment", "web", control("C-0016", "failed", "Medium"))
	inStaging.Namespace = "staging"
	inStaging.Labels[helpersv1.RelatedNamespaceMetadataKey] = "staging"
	r := &pagedSummaries{pageSize: 100, items: []v1beta1.WorkloadConfigurationScanSummary{inProd, inStaging}}
	out, _ := callFailingResources(t, r, map[string]any{"control_id": "C-0016"})
	assert.Equal(t, 2, out.Counts.Scanned)
	assert.Equal(t, 2, out.Total)
	require.Len(t, out.Resources, 2)
	assert.Equal(t, "prod", out.Resources[0].WorkloadNamespace)
	assert.Equal(t, "staging", out.Resources[1].WorkloadNamespace)

	out, _ = callFailingResources(t, r, map[string]any{"control_id": "C-9999"})
	assert.Contains(t, out.Note, "no configuration scan summary in any namespace includes control C-9999")
}

// A failed page fails the call rather than answering with partial counts.
func TestFailingResourcesFailsOnAFailedPage(t *testing.T) {
	r := &pagedSummaries{pageSize: 1, failOnPage: 2, items: []v1beta1.WorkloadConfigurationScanSummary{
		controlSummary("Deployment", "a", control("C-0016", "failed", "Medium")),
		controlSummary("Deployment", "b", control("C-0016", "failed", "Medium")),
	}}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"namespace": "prod", "control_id": "C-0016"}
	_, err := failingResourcesByControl(r)(context.Background(), req)
	require.ErrorContains(t, err, "storage unavailable")
}

// Odd data: an empty status, summaries from scans that disagree on the
// control's severity, and a control ID written in another case.
func TestFailingResourcesOddSummaries(t *testing.T) {
	r := &pagedSummaries{pageSize: 100, items: []v1beta1.WorkloadConfigurationScanSummary{
		controlSummary("Deployment", "b", control("c-0016", "failed", "High")),
		controlSummary("Deployment", "a", control("C-0016", "", "Medium")),
		controlSummary("Deployment", "c", nil),
	}}
	for range 5 {
		r.pages = 0
		out, _ := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016"})
		assert.Equal(t, failingControl{ID: "C-0016", Severity: "Medium"}, out.Control, "taken from the first summary by name")
		assert.Equal(t, map[string]int{"failed": 1, "unknown": 1}, out.Counts.ByStatus)
		assert.Equal(t, 2, out.Counts.Scanned)
	}
}

func TestFailingResourcesLimitBounds(t *testing.T) {
	r := &pagedSummaries{pageSize: 100}
	for i := range 600 {
		r.items = append(r.items, controlSummary("Deployment", fmt.Sprintf("app-%03d", i), control("C-0016", "failed", "Medium")))
	}
	out, _ := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016", "limit": 500.0})
	assert.Equal(t, 500, out.Returned)
	assert.Equal(t, 600, out.Total)
	assert.True(t, out.Truncated)
	for _, limit := range []any{0.0, 501.0, 1.5, "10"} {
		_, res := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": "C-0016", "limit": limit})
		require.True(t, res.IsError, "limit %v", limit)
		assert.Equal(t, ErrCodeInvalidArgument, toolErrorOf(t, res).Code)
	}
	for _, id := range []any{"", "  ", 16.0} {
		_, res := callFailingResources(t, r, map[string]any{"namespace": "prod", "control_id": id})
		require.True(t, res.IsError, "control_id %v", id)
		assert.Equal(t, ErrCodeInvalidArgument, toolErrorOf(t, res).Code)
	}
}
