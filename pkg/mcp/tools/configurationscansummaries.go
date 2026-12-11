package tools

import (
	"context"
	"slices"
	"strings"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConfigurationScanSummaryReader reads the configuration scan summaries. It
// is separate from Reader so that a Reader without it keeps building: the
// tool is only added when the Reader also implements it.
type ConfigurationScanSummaryReader interface {
	ListWorkloadConfigurationScanSummaries(ctx context.Context, namespace string, opts metav1.ListOptions) (*v1beta1.WorkloadConfigurationScanSummaryList, error)
}

// configurationScanSummariesPageSize is the page size of
// list_configuration_security_scan_summaries, as in kubescape mcpserver.
const configurationScanSummariesPageSize = 100

// The name, description and answer are the ones of kubescape mcpserver's tool.
var listConfigurationScanSummariesTool = readOnlyTool(
	"list_configuration_security_scan_summaries",
	mcp.WithDescription("List configuration scan results per resource: the failed controls (ID and severity) and the number of controls by status. Summaries are stored on every install; the full manifests behind get_configuration_security_scan_manifest are stored only when continuous scanning is enabled. kind, name and workload_namespace identify the scanned resource; for RBAC subjects the exact name is not stored, so name_label gives the name as a label value instead (at most 63 characters, may differ from the real name)."),
	mcp.WithString("namespace",
		mcp.Description("Namespace to list (optional, defaults to the namespace in the endpoint's URL). A workload's summary is stored in the workload's namespace; summaries of cluster-scoped and RBAC resources are in Kubescape's own namespace (usually kubescape)"),
	),
	mcp.WithString("min_severity",
		mcp.Description("Only list failed controls at or above this severity, and only resources that have one: Critical, High, Medium or Low (optional). A page can then be empty while continue is set"),
	),
	mcp.WithString("continue",
		mcp.Description("Optional Kubernetes continuation token for pagination"),
	),
	listLimitOption("summaries", configurationScanSummariesPageSize),
)

// configurationScanSummaryEntry is the configuration scan result of one
// resource, read from its WorkloadConfigurationScanSummary.
type configurationScanSummaryEntry struct {
	Namespace    string `json:"namespace"`
	ManifestName string `json:"manifest_name"`
	// Kind, Name and WorkloadNamespace identify the scanned resource. For
	// RBAC and cluster-scoped resources the summary is stored in Kubescape's
	// namespace, so Namespace is not the resource's namespace.
	Kind string `json:"kind,omitempty"`
	// Name is the exact resource name, set only when the WLID annotation
	// names the resource. Otherwise NameLabel holds the name label, which the
	// producer turns into a valid label value (invalid characters replaced,
	// lowercased, cut to 63 characters), so it may differ.
	Name              string                         `json:"name,omitempty"`
	NameLabel         string                         `json:"name_label,omitempty"`
	WorkloadNamespace string                         `json:"workload_namespace,omitempty"`
	FailedControls    []configurationScanFailedEntry `json:"failed_controls"`
	// StatusCounts counts every control of the summary by status, before
	// min_severity is applied.
	StatusCounts map[string]int `json:"status_counts"`
}

type configurationScanFailedEntry struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
}

type listConfigurationScanSummariesResult struct {
	Summaries []configurationScanSummaryEntry `json:"summaries"`
	Continue  string                          `json:"continue,omitempty"`
}

func listConfigurationScanSummaries(r ConfigurationScanSummaryReader) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		namespace, toolErr := stringArg(args, "namespace")
		if toolErr != nil {
			return toolErr, nil
		}
		if namespace == "" {
			namespace = defaultNamespace(ctx)
		}
		minSeverity, toolErr := parseControlMinSeverity(args)
		if toolErr != nil {
			return toolErr, nil
		}
		continueToken, toolErr := continueArg(args)
		if toolErr != nil {
			return toolErr, nil
		}
		limit, toolErr := listLimit(args, configurationScanSummariesPageSize)
		if toolErr != nil {
			return toolErr, nil
		}
		// A list without the full spec has no controls.
		list, err := r.ListWorkloadConfigurationScanSummaries(ctx, namespace, metav1.ListOptions{
			ResourceVersion: softwarecomposition.ResourceVersionFullSpec, Limit: limit, Continue: continueToken})
		if err != nil {
			return readError(err)
		}
		return jsonResult(listConfigurationScanSummariesResult{
			Summaries: configurationScanSummaryEntries(list.Items, minSeverity),
			Continue:  list.Continue,
		})
	}
}

// configurationScanSummaryEntries turns summaries into entries, most severe
// failed control first. With a minimum severity, failed controls below it are
// left out, and so are resources with no failed control left.
func configurationScanSummaryEntries(items []v1beta1.WorkloadConfigurationScanSummary, minSeverity severity) []configurationScanSummaryEntry {
	entries := make([]configurationScanSummaryEntry, 0, len(items))
	for _, item := range items {
		failed := []configurationScanFailedEntry{}
		counts := map[string]int{}
		for id, control := range item.Spec.Controls {
			status := strings.ToLower(control.Status.Status)
			counts[status]++
			if status != "failed" || parseSeverity(control.Severity.Severity) < minSeverity {
				continue
			}
			failed = append(failed, configurationScanFailedEntry{ID: id, Severity: control.Severity.Severity})
		}
		if minSeverity != severityUnknown && len(failed) == 0 {
			continue
		}
		slices.SortFunc(failed, func(a, b configurationScanFailedEntry) int {
			if sa, sb := parseSeverity(a.Severity), parseSeverity(b.Severity); sa != sb {
				return int(sb) - int(sa)
			}
			return strings.Compare(a.ID, b.ID)
		})
		id := summaryResource(&item)
		entries = append(entries, configurationScanSummaryEntry{
			Namespace:         id.Namespace,
			ManifestName:      id.ManifestName,
			Kind:              id.Kind,
			Name:              id.Name,
			NameLabel:         id.NameLabel,
			WorkloadNamespace: id.WorkloadNamespace,
			FailedControls:    failed,
			StatusCounts:      counts,
		})
	}
	return entries
}

// summaryResource is the resource a summary is about. For RBAC and
// cluster-scoped resources the summary is stored in Kubescape's namespace, so
// Namespace is not the resource's namespace. Name is the exact resource name,
// set only when the WLID annotation names the resource; otherwise NameLabel
// holds the name label, which the producer turns into a valid label value, so
// it may differ.
func summaryResource(item *v1beta1.WorkloadConfigurationScanSummary) failingResource {
	labels := item.GetLabels()
	r := failingResource{
		Namespace:         item.Namespace,
		ManifestName:      item.Name,
		Kind:              labels[helpersv1.RelatedKindMetadataKey],
		WorkloadNamespace: labels[helpersv1.RelatedNamespaceMetadataKey],
	}
	if name, ok := resourceNameFromWlid(item.GetAnnotations()[helpersv1.WlidMetadataKey], r.Kind); ok {
		r.Name = name
	} else {
		r.NameLabel = labels[helpersv1.RelatedNameMetadataKey]
	}
	return r
}

// resourceNameFromWlid returns the name in a WLID such as
// wlid://cluster-c/namespace-ns/deployment-web if the WLID is of the given
// kind. RBAC summaries carry the WLID of the binding, not of the subject.
func resourceNameFromWlid(wlid, kind string) (string, bool) {
	if wlid == "" || kind == "" {
		return "", false
	}
	// Resource names cannot contain "/"; cluster names can. The WLID kind is
	// lowercased with "-" removed.
	last := wlid[strings.LastIndex(wlid, "/")+1:]
	name, ok := strings.CutPrefix(last, strings.ReplaceAll(strings.ToLower(kind), "-", "")+"-")
	if !ok || name == "" {
		return "", false
	}
	return name, true
}
