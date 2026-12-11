package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The default and largest number of resources failing_resources_by_control
// lists (designs-and-proposals fix-what-matters.md, 7.4).
const (
	failingResourcesDefaultLimit = 50
	failingResourcesMaxLimit     = 500
)

var failingResourcesByControlTool = readOnlyTool(
	"failing_resources_by_control",
	mcp.WithDescription("List the resources that fail one configuration control, such as C-0016, in a namespace, read from the configuration scan summaries that Kubescape stores on every install. The answer starts with counts over every resource whose summary includes the control: by status, and the failing ones by kind. Then it lists up to limit failing resources, sorted by kind, namespace and name. When it is truncated, narrow_with gives how many failing resources each kind would leave: narrow with kind rather than reading every resource. A control that no summary in the namespace includes is answered with zero counts and a note. To read every resource of a kind beyond the maximum limit, page through list_configuration_security_scan_summaries. For a resource's failed paths and how to fix them, use get_configuration_security_scan_manifest with control_id (stored only when continuous scanning is enabled)."),
	mcp.WithString("control_id",
		mcp.Required(),
		mcp.Description("The control's ID, for example C-0016 (case is ignored)"),
	),
	mcp.WithString("namespace",
		mcp.Description("Namespace to read (optional, defaults to the namespace in the endpoint's URL). A workload's summary is stored in the workload's namespace; summaries of cluster-scoped and RBAC resources are in Kubescape's own namespace (usually kubescape)"),
	),
	mcp.WithString("kind",
		mcp.Description("Only list failing resources of this kind, for example Deployment (optional, case is ignored). The counts are over every kind"),
	),
	mcp.WithNumber("limit",
		mcp.Description(fmt.Sprintf("Maximum number of failing resources to list (optional, default %d, maximum %d)", failingResourcesDefaultLimit, failingResourcesMaxLimit)),
	),
)

// failingResource is one resource that fails the control, named as in
// list_configuration_security_scan_summaries.
type failingResource struct {
	Namespace         string `json:"namespace"`
	ManifestName      string `json:"manifest_name"`
	Kind              string `json:"kind,omitempty"`
	Name              string `json:"name,omitempty"`
	NameLabel         string `json:"name_label,omitempty"`
	WorkloadNamespace string `json:"workload_namespace,omitempty"`
}

type failingControl struct {
	ID       string `json:"id"`
	Severity string `json:"severity,omitempty"`
}

type failingResourcesCounts struct {
	// Scanned is the number of resources whose summary includes the control.
	Scanned      int            `json:"scanned"`
	ByStatus     map[string]int `json:"by_status"`
	FailedByKind map[string]int `json:"failed_by_kind"`
}

type failingResourcesNarrowing struct {
	Kind map[string]int `json:"kind"`
}

type failingResourcesResult struct {
	Control    failingControl             `json:"control"`
	Namespace  string                     `json:"namespace"`
	Counts     failingResourcesCounts     `json:"counts"`
	Total      int                        `json:"total"`
	Returned   int                        `json:"returned"`
	Truncated  bool                       `json:"truncated"`
	NarrowWith *failingResourcesNarrowing `json:"narrow_with,omitempty"`
	Resources  []failingResource          `json:"resources"`
	Note       string                     `json:"note,omitempty"`
}

// controlResult is what one summary says about the control.
type controlResult struct {
	resource failingResource
	status   string
	severity string
	id       string
}

func failingResourcesByControl(r ConfigurationScanSummaryReader) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		controlID, toolErr := stringArg(args, "control_id")
		if toolErr != nil {
			return toolErr, nil
		}
		if controlID = strings.TrimSpace(controlID); controlID == "" {
			return toolError(ErrCodeInvalidArgument, "control_id is required", map[string]any{"argument": "control_id"}), nil
		}
		namespace, toolErr := stringArg(args, "namespace")
		if toolErr != nil {
			return toolErr, nil
		}
		if namespace == "" {
			namespace = defaultNamespace(ctx)
		}
		kind, toolErr := stringArg(args, "kind")
		if toolErr != nil {
			return toolErr, nil
		}
		limit := failingResourcesDefaultLimit
		if l, set, toolErr := intArg(args, "limit"); toolErr != nil {
			return toolErr, nil
		} else if set {
			if l < 1 || l > failingResourcesMaxLimit {
				return toolError(ErrCodeInvalidArgument,
					fmt.Sprintf("limit must be between 1 and %d", failingResourcesMaxLimit),
					map[string]any{"argument": "limit"}), nil
			}
			limit = l
		}

		// Every summary of the namespace is read, a page at a time, and only
		// what it says about the control is kept. The continue token is the
		// row of the last summary read, so a summary rewritten during the read
		// can come again on a later page: the last copy read is kept. Summaries
		// are keyed by namespace and name: a reader that lists every namespace
		// for an empty namespace (kubescape mcpserver) returns summaries of the
		// same name from different namespaces.
		byName := map[string]controlResult{}
		cont := ""
		for {
			list, err := r.ListWorkloadConfigurationScanSummaries(ctx, namespace, metav1.ListOptions{
				ResourceVersion: softwarecomposition.ResourceVersionFullSpec,
				Limit:           configurationScanSummariesPageSize,
				Continue:        cont,
			})
			if err != nil {
				return readError(err)
			}
			for i := range list.Items {
				item := &list.Items[i]
				key := item.Namespace + "/" + item.Name
				res, ok := summaryControlResult(item, controlID)
				if !ok {
					delete(byName, key)
					continue
				}
				byName[key] = res
			}
			if list.Continue == "" || list.Continue == cont {
				break
			}
			cont = list.Continue
		}

		out := failingResourcesResult{
			Control:   failingControl{ID: controlID},
			Namespace: namespace,
			Counts:    failingResourcesCounts{ByStatus: map[string]int{}, FailedByKind: map[string]int{}},
			Resources: []failingResource{},
		}
		// In name order, so that the control's severity, if summaries from
		// different scans disagree on it, is the same on every call.
		names := make([]string, 0, len(byName))
		for name := range byName {
			names = append(names, name)
		}
		slices.Sort(names)
		var failing []failingResource
		for _, name := range names {
			res := byName[name]
			out.Counts.Scanned++
			out.Counts.ByStatus[res.status]++
			if out.Control.Severity == "" {
				out.Control.ID, out.Control.Severity = res.id, res.severity
			}
			if res.status != "failed" {
				continue
			}
			out.Counts.FailedByKind[res.resource.Kind]++
			if kind == "" || strings.EqualFold(res.resource.Kind, kind) {
				failing = append(failing, res.resource)
			}
		}
		slices.SortFunc(failing, compareFailingResources)
		out.Total = len(failing)
		if len(failing) > limit {
			out.Truncated = true
			failing = failing[:limit]
			if kind == "" && len(out.Counts.FailedByKind) > 1 {
				out.NarrowWith = &failingResourcesNarrowing{Kind: out.Counts.FailedByKind}
			}
		}
		out.Resources = append(out.Resources, failing...)
		out.Returned = len(out.Resources)
		if out.Counts.Scanned == 0 {
			where := fmt.Sprintf("in namespace %q", namespace)
			if namespace == "" {
				where = "in any namespace"
			}
			out.Note = fmt.Sprintf("no configuration scan summary %s includes control %s. A summary holds the controls that apply to its resource, from the frameworks Kubescape scanned with: check the control ID, and the namespace (a workload's summary is in the workload's namespace, those of cluster-scoped and RBAC resources in Kubescape's own namespace)", where, controlID)
		}
		return jsonResult(out)
	}
}

// summaryControlResult returns what summary says about the control, if it
// includes it.
func summaryControlResult(summary *v1beta1.WorkloadConfigurationScanSummary, controlID string) (controlResult, bool) {
	for id, control := range summary.Spec.Controls {
		if !strings.EqualFold(id, controlID) {
			continue
		}
		status := strings.ToLower(control.Status.Status)
		if status == "" {
			status = "unknown"
		}
		return controlResult{
			resource: summaryResource(summary),
			status:   status,
			severity: control.Severity.Severity,
			id:       id,
		}, true
	}
	return controlResult{}, false
}

func compareFailingResources(a, b failingResource) int {
	return cmpFirst(
		strings.Compare(a.Kind, b.Kind),
		strings.Compare(a.WorkloadNamespace, b.WorkloadNamespace),
		strings.Compare(a.Name, b.Name),
		strings.Compare(a.NameLabel, b.NameLabel),
		strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.ManifestName, b.ManifestName),
	)
}

// cmpFirst returns the first comparison that is not equal.
func cmpFirst(c ...int) int {
	for _, v := range c {
		if v != 0 {
			return v
		}
	}
	return 0
}
