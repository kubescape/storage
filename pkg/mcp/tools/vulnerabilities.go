package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	defaultVulnerabilityListLimit = 100
	maxVulnerabilityListLimit     = 500
	// A match is the whole grype record (details, CVSS, match details and
	// the package's locations), a few KB each, so pages are smaller.
	defaultCVEMatchLimit = 20
	maxCVEMatchLimit     = 100
)

var listVulnerabilitiesInManifestTool = readOnlyTool(
	"list_vulnerabilities_in_manifest",
	mcp.WithDescription("List the vulnerabilities in a given manifest, one entry per CVE and affected package, most severe first. The answer starts with counts of every entry by severity and fixable; when it is truncated, narrow_with gives how many entries each stricter filter (min_severity, fixable_only) would leave: narrow with those rather than paging through every entry. Long text fields are left out unless include_details is true. A workload's filtered report holds only the vulnerabilities in packages loaded at runtime; for one, the answer also counts the image's other vulnerabilities and marks each entry loaded yes, no or unknown (see loaded_only)."),
	mcp.WithString("namespace",
		mcp.Description("Namespace of the manifest (optional, defaults to the namespace in the endpoint's URL)"),
	),
	mcp.WithString("manifest_name",
		mcp.Required(),
		mcp.Description("Name of the manifest to list vulnerabilities from"),
	),
	mcp.WithString("min_severity",
		mcp.Description("Minimum severity to include: Critical, High, Medium, Low, Negligible (optional; by default every severity, including unclassified ones, is returned)"),
	),
	mcp.WithBoolean("fixable_only",
		mcp.Description("Only return vulnerabilities that have a fixed version (optional, default false)"),
	),
	mcp.WithBoolean("loaded_only",
		mcp.Description("Only return vulnerabilities in packages loaded at runtime (optional). Needs a workload's filtered report (list_vulnerability_manifests with level workload), where it defaults to true; set it to false to also list the image's other vulnerabilities, marked loaded no when the report was made from the container's completed profile and with the image report's scanner and database versions, unknown otherwise"),
	),
	mcp.WithBoolean("include_details",
		mcp.Description("Include description, CVSS, URLs, advisories and data source for each entry, and fix_data_source when the fixed version comes from another source (optional, default false; makes the response much larger)"),
	),
	mcp.WithNumber("limit",
		mcp.Description("Maximum number of entries to return (optional, default 100, maximum 500)"),
	),
	mcp.WithNumber("offset",
		mcp.Description("Number of entries to skip; pass the previous response's next_offset to get the next page (optional, default 0)"),
	),
	objectVersionOption("manifest"),
)

var listVulnerabilityMatchesForCVETool = readOnlyTool(
	"list_vulnerability_matches_for_cve",
	mcp.WithDescription("List the vulnerability matches (full grype records) for a given CVE in a given manifest, one per affected package and vulnerability source. Returns a page of results (see limit/offset) with the total count."),
	mcp.WithString("namespace",
		mcp.Description("Namespace of the manifest (optional, defaults to the namespace in the endpoint's URL)"),
	),
	mcp.WithString("manifest_name",
		mcp.Required(),
		mcp.Description("Name of the manifest to list vulnerabilities from"),
	),
	mcp.WithString("cve_id",
		mcp.Required(),
		mcp.Description("ID of the CVE to list matches for"),
	),
	mcp.WithNumber("limit",
		mcp.Description("Maximum number of matches to return (optional, default 20, maximum 100)"),
	),
	mcp.WithNumber("offset",
		mcp.Description("Number of matches to skip; pass the previous response's next_offset to get the next page (optional, default 0)"),
	),
	objectVersionOption("manifest"),
)

func listVulnerabilitiesInManifest(r Reader) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		namespace, name, toolErr := manifestArgs(ctx, args)
		if toolErr != nil {
			return toolErr, nil
		}
		opts, toolErr := parseVulnerabilityListOptions(args)
		if toolErr != nil {
			return toolErr, nil
		}
		version, toolErr := stringArg(args, "object_version")
		if toolErr != nil {
			return toolErr, nil
		}
		manifest, err := r.GetVulnerabilityManifest(ctx, namespace, name)
		if err != nil {
			return getError(err, "vulnerability manifest", namespace, name, "list_vulnerability_manifests")
		}

		filtered := manifest.Labels[helpersv1.ContextMetadataKey] == helpersv1.ContextMetadataKeyFiltered
		if !opts.loadedOnlySet {
			opts.loadedOnly = filtered
		}
		if opts.loadedOnly && !filtered {
			return toolError(ErrCodeInvalidArgument,
				fmt.Sprintf("vulnerability manifest %s/%s is not a workload's filtered report, so it does not say which packages are loaded at runtime; call list_vulnerability_manifests with level workload and call this tool with one of those reports (the ones with the same image-id use this image)", manifest.Namespace, manifest.Name),
				map[string]any{"argument": "loaded_only"}), nil
		}
		if !filtered {
			if toolErr := checkObjectVersion(version, "vulnerability manifest", manifest); toolErr != nil {
				return toolErr, nil
			}
			resp := listVulnerabilities(manifest.Spec.Payload.Matches, opts, nil)
			resp.ObjectVersion = objectVersion(manifest)
			return jsonResult(resp)
		}

		// A workload's filtered report: pair it with its image's full report,
		// which holds the vulnerabilities in packages that are not loaded.
		rt := newRuntimeInfo(manifest)
		matches := manifest.Spec.Payload.Matches
		image, err := findImageReport(ctx, r, manifest)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, err
		case apierrors.IsForbidden(err):
			rt.Note = fmt.Sprintf("the image's full report could not be read (%v), so only the loaded vulnerabilities are listed and counted", err)
		case err != nil:
			rt.Note = "the image's full report could not be read, so only the loaded vulnerabilities are listed and counted"
		case image == nil:
			rt.Note = "the image's full report is not stored (yet), so only the loaded vulnerabilities are listed and counted"
		default:
			rt.ImageReport = image.Name
			rt.addImageReport(image)
			// Grouping keeps the first match on an exact tie. Prefer the
			// later scan, falling back to the requested workload report
			// when either timestamp is missing or the times are equal.
			first, second := manifest, image
			workloadTime := manifest.Spec.Metadata.Report.CreatedAt
			imageTime := image.Spec.Metadata.Report.CreatedAt
			if !workloadTime.IsZero() && !imageTime.IsZero() && workloadTime.Before(&imageTime) {
				first, second = image, manifest
			}
			matches = slices.Concat(first.Spec.Payload.Matches, second.Spec.Payload.Matches)
		}
		got := pairVersion(manifest, image)
		if version != "" && version != got {
			return toolError(ErrCodeObjectChanged,
				fmt.Sprintf("vulnerability manifest %s/%s or its image's full report changed since object_version %q (it is now %q), for example after a rescan; start again from offset 0",
					manifest.Namespace, manifest.Name, version, got),
				map[string]any{"argument": "object_version", "object_version": got}), nil
		}
		resp := listVulnerabilities(matches, opts, rt)
		resp.ObjectVersion = got
		return jsonResult(resp)
	}
}

// profileStatusAnnotation on a workload's filtered report is the
// kubescape.io/status that the container's profile had when kubevuln made the
// report from it.
const profileStatusAnnotation = "kubescape.io/profile-status"

// runtimeInfo says which vulnerabilities of a workload's container are in
// packages loaded at runtime: the packages its filtered report names, whichever
// vulnerabilities it lists for them. The others are not loaded if the report was
// made from the container's complete profile and by the same scan setup as the
// image's report (see addImageReport), and unknown otherwise.
type runtimeInfo struct {
	WorkloadReport    string `json:"workload_report"`
	ImageReport       string `json:"image_report,omitempty"`
	ProfilingComplete bool   `json:"profiling_complete"`
	Note              string `json:"note,omitempty"`
	// loaded holds the filtered report's packages, PURL included; purls
	// and imagePURLs hold, per package without its PURL, the PURLs the
	// filtered and the image report give it ("" when they have none).
	loaded     map[[4]string]bool
	purls      map[[3]string]map[string]bool
	imagePURLs map[[3]string]map[string]bool
	// tool made the filtered report; otherScan is whether the image's report
	// was made by another scanner version or with another database.
	tool      v1beta1.VulnerabilityManifestToolMeta
	otherScan bool
}

func newRuntimeInfo(filtered *v1beta1.VulnerabilityManifest) *runtimeInfo {
	rt := &runtimeInfo{
		WorkloadReport: filtered.Name,
		// kubescape.io/completion only says that the container was watched
		// from its start: node-agent sets it as soon as it starts watching,
		// and kubevuln makes filtered reports from learning ("ready")
		// profiles too. A package not in the report is not loaded only if
		// the profile the report was made from had finished learning, which
		// the report has to say itself: reading the profile now cannot tell,
		// as it may have completed after the report was made.
		ProfilingComplete: filtered.Annotations[helpersv1.CompletionMetadataKey] == helpersv1.Full &&
			filtered.Annotations[profileStatusAnnotation] == helpersv1.Completed,
		loaded: make(map[[4]string]bool, len(filtered.Spec.Payload.Matches)),
		purls:  make(map[[3]string]map[string]bool, len(filtered.Spec.Payload.Matches)),
		tool:   filtered.Spec.Metadata.Tool,
	}
	for _, m := range filtered.Spec.Payload.Matches {
		rt.loaded[loadedKey(m)] = true
		k := packageKey(m)
		if rt.purls[k] == nil {
			rt.purls[k] = map[string]bool{}
		}
		rt.purls[k][m.Artifact.PURL] = true
	}
	return rt
}

// addImageReport records the PURLs of the image report's packages, and whether
// another scan setup made it. kubevuln makes a new image report once the scanner
// or the vulnerability database has another version, for every workload of the
// image; a workload's filtered report stays as it is until that workload is
// scanned again. A report names only packages with a vulnerability, so a loaded
// package that had none for the filtered report's scan is missing from it.
func (rt *runtimeInfo) addImageReport(image *v1beta1.VulnerabilityManifest) {
	if tool := image.Spec.Metadata.Tool; tool.Version != rt.tool.Version || tool.DatabaseVersion != rt.tool.DatabaseVersion {
		rt.otherScan = true
		rt.Note = fmt.Sprintf("the workload's report (scanner %q, database %q) and the image's full report (scanner %q, database %q) come from different scans, so a package the workload's report does not name may still be loaded: its vulnerabilities are unknown until the workload is scanned again",
			rt.tool.Version, rt.tool.DatabaseVersion, tool.Version, tool.DatabaseVersion)
	}
	rt.imagePURLs = make(map[[3]string]map[string]bool, len(image.Spec.Payload.Matches))
	for _, m := range image.Spec.Payload.Matches {
		k := packageKey(m)
		if rt.imagePURLs[k] == nil {
			rt.imagePURLs[k] = map[string]bool{}
		}
		rt.imagePURLs[k][m.Artifact.PURL] = true
	}
}

// loadedKey identifies a vulnerable package in both reports. kubevuln makes
// the filtered report from packages of the image's SBOM, so a package keeps
// its PURL in both, and the PURL tells apart packages that share a name,
// version and type, such as org.first:parser and org.second:parser in Maven.
// The vulnerability is not part of it: packages are loaded, not CVEs, and the
// image's report can list a newer CVE for a package both reports name.
func loadedKey(m v1beta1.Match) [4]string {
	return [4]string{m.Artifact.Name, m.Artifact.Version, string(m.Artifact.Type), m.Artifact.PURL}
}

// packageKey is loadedKey without the PURL.
func packageKey(m v1beta1.Match) [3]string {
	return [3]string{m.Artifact.Name, m.Artifact.Version, string(m.Artifact.Type)}
}

const (
	loadedYes     = "yes"
	loadedNo      = "no"
	loadedUnknown = "unknown"
)

// state is yes only for a package the filtered report names with the same
// PURL. When the filtered report names the same name, version and type under
// another PURL, that is another package only if the image report holds
// it too (org.first:parser next to org.second:parser). Otherwise, or when
// either side has no PURL, the two reports may write one package's PURL
// differently (after a rescan with a newer scanner, say), so which package
// the filtered report means cannot be told: the state is unknown, never yes
// or no. A package the filtered report does not name is no only when that
// report was made from the complete profile and by the image report's scan
// setup.
func (rt *runtimeInfo) state(m v1beta1.Match) string {
	if rt.loaded[loadedKey(m)] {
		return loadedYes
	}
	k := packageKey(m)
	if purls := rt.purls[k]; len(purls) > 0 {
		if m.Artifact.PURL == "" {
			return loadedUnknown
		}
		for purl := range purls {
			if purl == "" || !rt.imagePURLs[k][purl] {
				return loadedUnknown
			}
		}
	}
	if rt.ProfilingComplete && !rt.otherScan {
		return loadedNo
	}
	return loadedUnknown
}

// findImageReport returns the full report of the image a workload's filtered
// report was made for: the report in the same namespace with the same
// image-id that belongs to no workload. kubevuln writes one per image. It
// returns nil when there is none, and the first by name if there are several.
func findImageReport(ctx context.Context, r Reader, filtered *v1beta1.VulnerabilityManifest) (*v1beta1.VulnerabilityManifest, error) {
	imageID := filtered.Annotations[helpersv1.ImageIDMetadataKey]
	if imageID == "" {
		return nil, nil
	}
	opts := metav1.ListOptions{
		LabelSelector: helpersv1.ContextMetadataKey + "=" + helpersv1.ContextMetadataKeyNonFiltered,
		Limit:         imageReportPageSize,
	}
	name := ""
	for {
		list, err := r.ListVulnerabilityManifests(ctx, filtered.Namespace, opts)
		if err != nil {
			return nil, err
		}
		for _, m := range list.Items {
			if m.Annotations[helpersv1.ImageIDMetadataKey] == imageID && m.Annotations[helpersv1.WlidMetadataKey] == "" &&
				(name == "" || m.Name < name) {
				name = m.Name
			}
		}
		if list.Continue == "" {
			break
		}
		opts.Continue = list.Continue
	}
	if name == "" {
		return nil, nil
	}
	image, err := r.GetVulnerabilityManifest(ctx, filtered.Namespace, name)
	if apierrors.IsNotFound(err) {
		// Deleted between the list and the get.
		return nil, nil
	}
	if err != nil {
		// A failed read must not contribute to the pair version.
		return nil, err
	}
	return image, nil
}

// imageReportPageSize is the page size of the search for an image's full
// report. Storage lists metadata only, so a page is small.
const imageReportPageSize = 500

// pairVersion is the object_version of an answer read from a filtered report
// and, when found, its image's full report: a rescan changes either.
func pairVersion(filtered, image *v1beta1.VulnerabilityManifest) string {
	v := objectVersion(filtered)
	if image != nil {
		v += "," + objectVersion(image)
	}
	if strings.Trim(v, ",") == "" {
		return ""
	}
	return v
}

func listVulnerabilityMatchesForCVE(r Reader) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		namespace, name, toolErr := manifestArgs(ctx, args)
		if toolErr != nil {
			return toolErr, nil
		}
		cveID, toolErr := requiredStringArg(args, "cve_id")
		if toolErr != nil {
			return toolErr, nil
		}
		p, toolErr := parsePage(args, defaultCVEMatchLimit, maxCVEMatchLimit)
		if toolErr != nil {
			return toolErr, nil
		}
		version, toolErr := stringArg(args, "object_version")
		if toolErr != nil {
			return toolErr, nil
		}
		manifest, err := r.GetVulnerabilityManifest(ctx, namespace, name)
		if err != nil {
			return getError(err, "vulnerability manifest", namespace, name, "list_vulnerability_manifests")
		}
		if toolErr := checkObjectVersion(version, "vulnerability manifest", manifest); toolErr != nil {
			return toolErr, nil
		}
		resp := matchesForCVE(manifest.Spec.Payload.Matches, cveID, p)
		resp.ObjectVersion = objectVersion(manifest)
		return jsonResult(resp)
	}
}

type cveMatchListResponse struct {
	CVEID         string `json:"cve_id"`
	ObjectVersion string `json:"object_version,omitempty"`
	pageInfo
	Matches []v1beta1.Match `json:"matches"`
}

// matchesForCVE returns a page of the matches of cveID, ordered by package
// (name, version, type, purl) and then by vulnerability namespace and data
// source, so that paging with offset is stable.
func matchesForCVE(all []v1beta1.Match, cveID string, p page) cveMatchListResponse {
	matches := []v1beta1.Match{}
	for _, m := range all {
		if m.Vulnerability.ID == cveID {
			matches = append(matches, m)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		for _, k := range [][2]string{
			{a.Artifact.Name, b.Artifact.Name},
			{a.Artifact.Version, b.Artifact.Version},
			{string(a.Artifact.Type), string(b.Artifact.Type)},
			{a.Artifact.PURL, b.Artifact.PURL},
			{a.Vulnerability.Namespace, b.Vulnerability.Namespace},
			{a.Vulnerability.DataSource, b.Vulnerability.DataSource},
		} {
			if k[0] != k[1] {
				return k[0] < k[1]
			}
		}
		return false
	})
	resp := cveMatchListResponse{CVEID: cveID}
	resp.Matches, resp.pageInfo = paginate(matches, p)
	return resp
}

// manifestArgs returns the namespace (the path namespace when not given) and
// the name of the manifest a tool reads.
func manifestArgs(ctx context.Context, args map[string]any) (namespace, name string, toolErr *mcp.CallToolResult) {
	if namespace, toolErr = stringArg(args, "namespace"); toolErr != nil {
		return "", "", toolErr
	}
	if namespace == "" {
		namespace = defaultNamespace(ctx)
	}
	if name, toolErr = requiredStringArg(args, "manifest_name"); toolErr != nil {
		return "", "", toolErr
	}
	return namespace, name, nil
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal result: %w", err)
	}
	return mcp.NewToolResultText(string(b)), nil
}

// severity is a vulnerability severity in order, so that it can be filtered by
// a threshold whatever the case of grype's severity string.
type severity int

const (
	severityUnknown severity = iota
	severityNegligible
	severityLow
	severityMedium
	severityHigh
	severityCritical
)

func (s severity) String() string {
	switch s {
	case severityCritical:
		return "Critical"
	case severityHigh:
		return "High"
	case severityMedium:
		return "Medium"
	case severityLow:
		return "Low"
	case severityNegligible:
		return "Negligible"
	default:
		return "Unknown"
	}
}

// parseSeverity reads a grype severity, ignoring case. Anything else, including
// an empty string, is severityUnknown, which sorts below every known level.
func parseSeverity(s string) severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return severityCritical
	case "high":
		return severityHigh
	case "medium":
		return severityMedium
	case "low":
		return severityLow
	case "negligible":
		return severityNegligible
	default:
		return severityUnknown
	}
}

// vulnerabilityEntry is one match of a CVE against a package. The package is
// part of the entry: the same CVE often matches several packages, and without
// it those entries are indistinguishable.
type vulnerabilityEntry struct {
	ID          string             `json:"id"`
	Severity    string             `json:"severity"`
	Package     string             `json:"package"`
	Version     string             `json:"version"`
	PackageType string             `json:"package_type"`
	PURL        string             `json:"purl,omitempty"`
	Fix         v1beta1.Fix        `json:"fix"`
	Description string             `json:"description,omitempty"`
	Cvss        []v1beta1.Cvss     `json:"cvss,omitempty"`
	URLs        []string           `json:"urls,omitempty"`
	Advisories  []v1beta1.Advisory `json:"advisories,omitempty"`
	DataSource  string             `json:"data_source,omitempty"`
	// Loaded is yes, no or unknown when the manifest is a workload's filtered
	// report, and left out when nothing says which packages are loaded.
	Loaded string `json:"loaded,omitempty"`
	// FixDataSource is the data source of the fix when it is not the one in
	// DataSource: the entry's severity and its fix came from two records.
	FixDataSource string `json:"fix_data_source,omitempty"`

	severity severity
}

type vulnerabilityListResponse struct {
	ObjectVersion string `json:"object_version,omitempty"`
	Total         int    `json:"total"`
	Returned      int    `json:"returned"`
	Truncated     bool   `json:"truncated"`
	NextOffset    *int   `json:"next_offset,omitempty"`
	// Counts covers every deduplicated entry before any filters, including loaded_only.
	Counts  vulnerabilityCounts  `json:"counts"`
	Summary vulnerabilitySummary `json:"vulnerability_summary"`
	// NarrowWith is set when the answer is truncated: for each filter that
	// would cut the current result, how many entries it would leave. Narrowing
	// keeps an agent's context small; paging through every entry does not.
	NarrowWith *vulnerabilityNarrowing `json:"narrow_with,omitempty"`
	// Runtime names the reports behind the loaded signal, for a workload's
	// filtered report.
	Runtime         *runtimeInfo         `json:"runtime,omitempty"`
	Vulnerabilities []vulnerabilityEntry `json:"vulnerabilities"`
}

type severityCount struct {
	All     int  `json:"all"`
	Fixable int  `json:"fixable"`
	Loaded  *int `json:"loaded,omitempty"`
}

type vulnerabilityCounts struct {
	All     int `json:"all"`
	Fixable int `json:"fixable"`
	// Loaded is set when the manifest is a workload's filtered report.
	Loaded *int `json:"loaded,omitempty"`
	// BySeverity has only the severities present in the manifest.
	BySeverity map[string]severityCount `json:"by_severity"`
}

// vulnerabilitySummary matches the Kubescape MCP server's image scan summary.
// Severity and fixability describe the whole result, even on an empty page.
type vulnerabilitySummary struct {
	WholeTotal     int                         `json:"whole_total"`
	FilteredTotal  int                         `json:"filtered_total"`
	Returned       int                         `json:"returned"`
	SeverityCounts vulnerabilitySeverityCounts `json:"severity_counts"`
	FixableCount   int                         `json:"fixable_count"`
}

type vulnerabilitySeverityCounts struct {
	Critical   int `json:"critical"`
	High       int `json:"high"`
	Medium     int `json:"medium"`
	Low        int `json:"low"`
	Negligible int `json:"negligible"`
	Unknown    int `json:"unknown,omitempty"`
}

type vulnerabilityNarrowing struct {
	// MinSeverity maps a stricter min_severity to the entries it would leave.
	MinSeverity map[string]int `json:"min_severity,omitempty"`
	// FixableOnly is the entries fixable_only would leave.
	FixableOnly *int `json:"fixable_only,omitempty"`
	// LoadedOnly is the entries loaded_only would leave.
	LoadedOnly *int `json:"loaded_only,omitempty"`
}

type vulnerabilityListOptions struct {
	minSeverity    severity // severityUnknown means no filter
	fixableOnly    bool
	loadedOnly     bool
	loadedOnlySet  bool // loaded_only was given; its default depends on the manifest
	includeDetails bool
	limit          int
	offset         int
}

// parseVulnerabilityListOptions reads the optional filter and paging arguments
// of list_vulnerabilities_in_manifest.
func parseVulnerabilityListOptions(args map[string]any) (vulnerabilityListOptions, *mcp.CallToolResult) {
	opts := vulnerabilityListOptions{limit: defaultVulnerabilityListLimit}

	minSeverity, toolErr := stringArg(args, "min_severity")
	if toolErr != nil {
		return opts, toolErr
	}
	if minSeverity != "" {
		opts.minSeverity = parseSeverity(minSeverity)
		if opts.minSeverity == severityUnknown {
			return opts, toolError(ErrCodeInvalidArgument,
				fmt.Sprintf("min_severity must be one of Critical, High, Medium, Low, Negligible (got %q)", minSeverity),
				map[string]any{"argument": "min_severity", "supported_values": []string{"Critical", "High", "Medium", "Low", "Negligible"}})
		}
	}

	if opts.fixableOnly, toolErr = boolArg(args, "fixable_only"); toolErr != nil {
		return opts, toolErr
	}
	// null is the same as not given: the default depends on the manifest.
	if opts.loadedOnlySet = args["loaded_only"] != nil; opts.loadedOnlySet {
		if opts.loadedOnly, toolErr = boolArg(args, "loaded_only"); toolErr != nil {
			return opts, toolErr
		}
	}
	if opts.includeDetails, toolErr = boolArg(args, "include_details"); toolErr != nil {
		return opts, toolErr
	}

	p, toolErr := parsePage(args, defaultVulnerabilityListLimit, maxVulnerabilityListLimit)
	if toolErr != nil {
		return opts, toolErr
	}
	opts.limit, opts.offset = p.limit, p.offset
	return opts, nil
}

// listVulnerabilities filters the manifest's matches and orders them by
// severity (most severe first, unclassified last), then CVE ID, package,
// version, package type and PURL, so that paging with offset is stable.
//
// Matches of the same CVE in the same package (PURL, name, version and type)
// are reported once, since nothing in the entry would tell them apart: one
// package installed in several places, or the same CVE reported from several
// vulnerability namespaces. Those namespaces can disagree on severity and on
// whether a fix exists, so the reported entry takes the most severe match and
// the best available fix among them, and the filters apply afterwards. The
// first match breaks ties on severity, namespace and data source. Records
// without a PURL are not merged into packages with a known PURL.
//
// With rt (a workload's filtered report), every entry is marked loaded yes,
// no or unknown, the counts include how many are loaded, and loaded_only
// applies; a group is loaded when any of its matches is. Without rt, the
// answer has no loaded signal.
//
// This is the same as kubescape mcpserver's list_vulnerabilities_in_manifest.
func listVulnerabilities(matches []v1beta1.Match, opts vulnerabilityListOptions, rt *runtimeInfo) vulnerabilityListResponse {
	type candidate struct {
		match    v1beta1.Match
		severity severity
	}
	// better orders duplicates: more severe first, then by vulnerability
	// namespace and data source, which grype uses to tell them apart.
	better := func(a, b candidate) bool {
		if a.severity != b.severity {
			return a.severity > b.severity
		}
		if a.match.Vulnerability.Namespace != b.match.Vulnerability.Namespace {
			return a.match.Vulnerability.Namespace < b.match.Vulnerability.Namespace
		}
		return a.match.Vulnerability.DataSource < b.match.Vulnerability.DataSource
	}
	type group struct {
		best, bestFixed candidate
		hasFixed        bool
		loaded          string
	}
	// mergeLoaded keeps the strongest state of a group's matches.
	mergeLoaded := func(a, b string) string {
		for _, s := range []string{loadedYes, loadedUnknown, loadedNo} {
			if a == s || b == s {
				return s
			}
		}
		return ""
	}
	groups := make([]group, 0, len(matches))
	index := make(map[[5]string]int, len(matches))
	for _, m := range matches {
		c := candidate{match: m, severity: parseSeverity(m.Vulnerability.Severity)}
		fixed := hasFix(m.Vulnerability.Fix)
		// Name, version and type alone lose ecosystem namespaces, for example
		// org.first:parser and org.second:parser in Maven, so the PURL is part
		// of the key. Empty PURLs keep the name/version/type grouping.
		key := [5]string{m.Vulnerability.ID, m.Artifact.Name, m.Artifact.Version, string(m.Artifact.Type), m.Artifact.PURL}
		loaded := ""
		if rt != nil {
			loaded = rt.state(m)
		}
		i, ok := index[key]
		if !ok {
			index[key] = len(groups)
			groups = append(groups, group{best: c, bestFixed: c, hasFixed: fixed, loaded: loaded})
			continue
		}
		g := &groups[i]
		g.loaded = mergeLoaded(g.loaded, loaded)
		if better(c, g.best) {
			g.best = c
		}
		if fixed && (!g.hasFixed || better(c, g.bestFixed)) {
			g.bestFixed, g.hasFixed = c, true
		}
	}

	entries := make([]vulnerabilityEntry, 0, len(groups))
	counts := vulnerabilityCounts{BySeverity: map[string]severityCount{}}
	if rt != nil {
		counts.Loaded = new(int)
	}
	type kept struct {
		severity severity
		fixable  bool
		loaded   bool
	}
	all := make([]kept, 0, len(groups))
	for _, g := range groups {
		c := g.best
		if g.hasFixed {
			c.match.Vulnerability.Fix = g.bestFixed.match.Vulnerability.Fix
		}
		m, v := c.match, c.match.Vulnerability
		fixable := hasFix(v.Fix)
		loaded := g.loaded == loadedYes
		all = append(all, kept{c.severity, fixable, loaded})
		sc := counts.BySeverity[c.severity.String()]
		sc.All++
		counts.All++
		if fixable {
			sc.Fixable++
			counts.Fixable++
		}
		if rt != nil {
			if sc.Loaded == nil {
				sc.Loaded = new(int)
			}
			if loaded {
				*sc.Loaded++
				*counts.Loaded++
			}
		}
		counts.BySeverity[c.severity.String()] = sc
		if c.severity < opts.minSeverity {
			continue
		}
		if opts.fixableOnly && !hasFix(v.Fix) {
			continue
		}
		if opts.loadedOnly && !loaded {
			continue
		}
		entry := vulnerabilityEntry{
			ID:          v.ID,
			Severity:    c.severity.String(),
			Package:     m.Artifact.Name,
			Version:     m.Artifact.Version,
			PackageType: string(m.Artifact.Type),
			PURL:        m.Artifact.PURL,
			Fix:         v.Fix,
			Loaded:      g.loaded,
			severity:    c.severity,
		}
		if entry.Fix.Versions == nil {
			entry.Fix.Versions = []string{}
		}
		if opts.includeDetails {
			entry.Description = v.Description
			entry.Cvss = v.Cvss
			entry.URLs = v.URLs
			entry.Advisories = v.Advisories
			entry.DataSource = v.DataSource
			if fixSource := g.bestFixed.match.Vulnerability.DataSource; g.hasFixed && fixSource != v.DataSource {
				entry.FixDataSource = fixSource
			}
		}
		entries = append(entries, entry)
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.severity != b.severity {
			return a.severity > b.severity
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		if a.Package != b.Package {
			return a.Package < b.Package
		}
		if a.Version != b.Version {
			return a.Version < b.Version
		}
		if a.PackageType != b.PackageType {
			return a.PackageType < b.PackageType
		}
		return a.PURL < b.PURL
	})

	resp := vulnerabilityListResponse{Total: len(entries), Counts: counts, Runtime: rt, Vulnerabilities: []vulnerabilityEntry{}}
	if opts.offset < len(entries) {
		end := min(opts.offset+opts.limit, len(entries))
		resp.Vulnerabilities = entries[opts.offset:end]
		if end < len(entries) {
			resp.Truncated = true
			next := end
			resp.NextOffset = &next
		}
	}
	resp.Returned = len(resp.Vulnerabilities)
	resp.Summary = vulnerabilitySummary{
		WholeTotal:    counts.All,
		FilteredTotal: resp.Total,
		Returned:      resp.Returned,
		FixableCount:  counts.Fixable,
		SeverityCounts: vulnerabilitySeverityCounts{
			Critical:   counts.BySeverity[severityCritical.String()].All,
			High:       counts.BySeverity[severityHigh.String()].All,
			Medium:     counts.BySeverity[severityMedium.String()].All,
			Low:        counts.BySeverity[severityLow.String()].All,
			Negligible: counts.BySeverity[severityNegligible.String()].All,
			Unknown:    counts.BySeverity[severityUnknown.String()].All,
		},
	}
	if resp.Truncated {
		resp.NarrowWith = narrowVulnerabilities(len(entries), opts, rt != nil, func(minSeverity severity, fixableOnly, loadedOnly bool) int {
			n := 0
			for _, k := range all {
				if k.severity >= minSeverity && (!fixableOnly || k.fixable) && (!loadedOnly || k.loaded) {
					n++
				}
			}
			return n
		})
	}
	return resp
}

// narrowVulnerabilities returns the filters that would leave fewer than total
// entries, but at least one, on top of the filters already set. count gives
// the entries left by a min_severity, fixable_only and loaded_only; loaded_only
// is offered only when the loaded signal is known.
func narrowVulnerabilities(total int, opts vulnerabilityListOptions, loadedKnown bool, count func(severity, bool, bool) int) *vulnerabilityNarrowing {
	n := &vulnerabilityNarrowing{}
	for s := opts.minSeverity + 1; s <= severityCritical; s++ {
		if left := count(s, opts.fixableOnly, opts.loadedOnly); left > 0 && left < total {
			if n.MinSeverity == nil {
				n.MinSeverity = map[string]int{}
			}
			n.MinSeverity[s.String()] = left
		}
	}
	if !opts.fixableOnly {
		if left := count(opts.minSeverity, true, opts.loadedOnly); left > 0 && left < total {
			n.FixableOnly = &left
		}
	}
	if loadedKnown && !opts.loadedOnly {
		if left := count(opts.minSeverity, opts.fixableOnly, true); left > 0 && left < total {
			n.LoadedOnly = &left
		}
	}
	if n.MinSeverity == nil && n.FixableOnly == nil && n.LoadedOnly == nil {
		return nil
	}
	return n
}

// hasFix reports whether a fixed version is available.
func hasFix(fix v1beta1.Fix) bool {
	return fix.State == "fixed" && len(fix.Versions) > 0
}
