package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const testImageID = "docker.io/library/nginx@sha256:0001"

// imageReport is the full report kubevuln stores for an image: no WLID.
func imageReport(name, imageID, rv string, matches ...v1beta1.Match) v1beta1.VulnerabilityManifest {
	return v1beta1.VulnerabilityManifest{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "kubescape", UID: types.UID("uid-" + name), ResourceVersion: rv,
			Labels:      map[string]string{helpersv1.ContextMetadataKey: helpersv1.ContextMetadataKeyNonFiltered},
			Annotations: map[string]string{helpersv1.ImageIDMetadataKey: imageID},
		},
		Spec: v1beta1.VulnerabilityManifestSpec{Payload: v1beta1.GrypeDocument{Matches: matches}},
	}
}

// workloadReport is the filtered report of one workload container: only the
// vulnerabilities in packages loaded at runtime. completion is the profiling
// state; empty leaves the annotation out.
func workloadReport(name, imageID, completion string, matches ...v1beta1.Match) v1beta1.VulnerabilityManifest {
	m := v1beta1.VulnerabilityManifest{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "kubescape", UID: types.UID("uid-" + name), ResourceVersion: "1",
			Labels: map[string]string{helpersv1.ContextMetadataKey: helpersv1.ContextMetadataKeyFiltered},
			Annotations: map[string]string{
				helpersv1.ImageIDMetadataKey:       imageID,
				helpersv1.WlidMetadataKey:          "wlid://cluster-kind/namespace-shop/deployment-web",
				helpersv1.ContainerNameMetadataKey: "nginx",
			},
		},
		Spec: v1beta1.VulnerabilityManifestSpec{Payload: v1beta1.GrypeDocument{Matches: matches}},
	}
	if completion != "" {
		m.Annotations[helpersv1.CompletionMetadataKey] = completion
	}
	return m
}

// completedReport is a filtered report kubevuln made from the container's
// profile once it had finished learning: watched from the container's start,
// status completed.
func completedReport(name, imageID string, matches ...v1beta1.Match) v1beta1.VulnerabilityManifest {
	m := workloadReport(name, imageID, helpersv1.Full, matches...)
	m.Annotations[profileStatusAnnotation] = helpersv1.Completed
	return m
}

var (
	loadedCritical = vulnMatch("CVE-2026-0001", "Critical", "libssl3", "3.0.11", "fixed", "3.0.13")
	idleCritical   = vulnMatch("CVE-2026-0002", "Critical", "libxml2", "2.9.14", "fixed", "2.9.14+1")
	idleHigh       = vulnMatch("CVE-2026-0003", "High", "tar", "1.34", "not-fixed")
)

func callLoaded(t *testing.T, r Reader, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = "list_vulnerabilities_in_manifest"
	req.Params.Arguments = args
	res, err := listVulnerabilitiesInManifest(r)(WithDefaultNamespace(context.Background(), "kubescape"), req)
	require.NoError(t, err)
	return res
}

func loadedList(t *testing.T, r Reader, args map[string]any) vulnerabilityListResponse {
	t.Helper()
	res := callLoaded(t, r, args)
	require.False(t, res.IsError, resultText(t, res))
	var resp vulnerabilityListResponse
	require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &resp))
	return resp
}

func loadedStates(resp vulnerabilityListResponse) map[string]string {
	out := map[string]string{}
	for _, v := range resp.Vulnerabilities {
		out[v.ID+"/"+v.Package] = v.Loaded
	}
	return out
}

func TestLoaded_CompleteProfilingMarksOthersNotLoaded(t *testing.T) {
	r := newMemReader(
		imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical, idleHigh),
		completedReport("deployment-web-nginx", testImageID, loadedCritical),
	)

	// Default: only the loaded entries, as before, but counted against the image.
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx"})
	assert.Equal(t, []string{"CVE-2026-0001/libssl3"}, entryKeys(resp))
	assert.Equal(t, "yes", resp.Vulnerabilities[0].Loaded)
	assert.Equal(t, 3, resp.Counts.All)
	require.NotNil(t, resp.Counts.Loaded)
	assert.Equal(t, 1, *resp.Counts.Loaded)
	assert.Equal(t, 1, *resp.Counts.BySeverity["Critical"].Loaded)
	assert.Equal(t, 0, *resp.Counts.BySeverity["High"].Loaded)
	require.NotNil(t, resp.Runtime)
	assert.Equal(t, runtimeInfo{WorkloadReport: "deployment-web-nginx", ImageReport: "nginx-0001", ProfilingComplete: true},
		runtimeInfo{WorkloadReport: resp.Runtime.WorkloadReport, ImageReport: resp.Runtime.ImageReport, ProfilingComplete: resp.Runtime.ProfilingComplete, Note: resp.Runtime.Note})
	assert.Equal(t, "uid-deployment-web-nginx/1,uid-nginx-0001/7", resp.ObjectVersion)

	// loaded_only false: the image's other vulnerabilities, not loaded.
	resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0002/libxml2": "no", "CVE-2026-0003/tar": "no"}, loadedStates(resp))
	assert.Equal(t, 3, resp.Total)
}

func TestLoaded_PartialOrMissingProfilingIsUnknown(t *testing.T) {
	for _, completion := range []string{helpersv1.Partial, ""} {
		t.Run(fmt.Sprintf("completion=%q", completion), func(t *testing.T) {
			r := newMemReader(
				imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical),
				workloadReport("deployment-web-nginx", testImageID, completion, loadedCritical),
			)
			resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
			assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0002/libxml2": "unknown"}, loadedStates(resp))
			assert.False(t, resp.Runtime.ProfilingComplete)
			// unknown is not loaded: loaded_only keeps only "yes".
			resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": true})
			assert.Equal(t, []string{"CVE-2026-0001/libssl3"}, entryKeys(resp))
		})
	}
}

func TestLoaded_OnlyInFilteredReportIsKept(t *testing.T) {
	// The filtered report can hold a vulnerability the image's report does
	// not (scanned at another time, with another database): it is listed and
	// counted, as loaded.
	newer := vulnMatch("CVE-2026-0009", "High", "zlib1g", "1.2.13", "fixed", "1.2.13+1")
	r := newMemReader(
		imageReport("nginx-0001", testImageID, "7", loadedCritical, idleHigh),
		completedReport("deployment-web-nginx", testImageID, loadedCritical, newer),
	)
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0003/tar": "no", "CVE-2026-0009/zlib1g": "yes"}, loadedStates(resp))
	assert.Equal(t, 3, resp.Counts.All)
	assert.Equal(t, 2, *resp.Counts.Loaded)
}

func TestLoaded_ImageReportNotFound(t *testing.T) {
	for name, image := range map[string]v1beta1.VulnerabilityManifest{
		"other image":         imageReport("redis-0002", "docker.io/library/redis@sha256:0002", "3", idleHigh),
		"workload, not image": completedReport("other-workload", testImageID, idleHigh),
	} {
		t.Run(name, func(t *testing.T) {
			if image.Labels[helpersv1.ContextMetadataKey] == helpersv1.ContextMetadataKeyFiltered {
				// A relevancy-off workload report: non-filtered, with a WLID.
				image.Labels[helpersv1.ContextMetadataKey] = helpersv1.ContextMetadataKeyNonFiltered
			}
			r := newMemReader(image, completedReport("deployment-web-nginx", testImageID, loadedCritical))
			resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
			assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes"}, loadedStates(resp))
			assert.Empty(t, resp.Runtime.ImageReport)
			assert.Contains(t, resp.Runtime.Note, "not stored")
			assert.Equal(t, "uid-deployment-web-nginx/1", resp.ObjectVersion)
		})
	}
}

func TestLoaded_NoImageIDAnnotation(t *testing.T) {
	w := completedReport("deployment-web-nginx", "", loadedCritical)
	r := newMemReader(imageReport("nginx-0001", "", "7", loadedCritical, idleHigh), w)
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes"}, loadedStates(resp))
	assert.Contains(t, resp.Runtime.Note, "not stored")
}

func TestLoaded_SeveralImageReportsTakesFirstByName(t *testing.T) {
	r := newMemReader(
		imageReport("nginx-b", testImageID, "2", loadedCritical, idleHigh),
		imageReport("nginx-a", testImageID, "1", loadedCritical, idleCritical),
		completedReport("deployment-web-nginx", testImageID, loadedCritical),
	)
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	assert.Equal(t, "nginx-a", resp.Runtime.ImageReport)
	assert.Contains(t, loadedStates(resp), "CVE-2026-0002/libxml2")
}

func TestLoaded_SearchPagesThroughManyReports(t *testing.T) {
	var manifests []v1beta1.VulnerabilityManifest
	for i := range imageReportPageSize + 5 {
		manifests = append(manifests, imageReport(fmt.Sprintf("img-%04d", i), fmt.Sprintf("other@sha256:%d", i), "1"))
	}
	manifests = append(manifests,
		imageReport("zz-nginx", testImageID, "9", loadedCritical, idleHigh),
		completedReport("deployment-web-nginx", testImageID, loadedCritical))
	resp := loadedList(t, newMemReader(manifests...), map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	assert.Equal(t, "zz-nginx", resp.Runtime.ImageReport)
	assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0003/tar": "no"}, loadedStates(resp))
}

// listErrReader fails every list of vulnerability manifests with err.
type listErrReader struct {
	*memReader
	err error
}

func (r listErrReader) ListVulnerabilityManifests(context.Context, string, metav1.ListOptions) (*v1beta1.VulnerabilityManifestList, error) {
	return nil, r.err
}

type imageGetErrReader struct{ *memReader }

func (r imageGetErrReader) GetVulnerabilityManifest(ctx context.Context, namespace, name string) (*v1beta1.VulnerabilityManifest, error) {
	m, err := r.memReader.GetVulnerabilityManifest(ctx, namespace, name)
	if name == "nginx-0001" {
		// A failed get must not contribute even a partially decoded object.
		return m, errors.New("image get failed")
	}
	return m, err
}

func TestLoaded_ImageReportSearchErrors(t *testing.T) {
	base := newMemReader(
		imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical, idleHigh),
		completedReport("deployment-web-nginx", testImageID, loadedCritical, idleHigh),
	)
	for name, r := range map[string]Reader{
		"forbidden": listErrReader{base, forbidden("list", "vulnerabilitymanifests", "kubescape", "")},
		"list":      listErrReader{base, errors.New("storage is down")},
		"get":       imageGetErrReader{base},
	} {
		t.Run(name, func(t *testing.T) {
			args := map[string]any{"manifest_name": "deployment-web-nginx"}
			resp := loadedList(t, r, args)
			assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0003/tar": "yes"}, loadedStates(resp))

			args["loaded_only"], args["limit"] = false, 1.0
			first := loadedList(t, r, args)
			assert.Contains(t, first.Runtime.Note, "could not be read")
			assert.Contains(t, first.Runtime.Note, "only the loaded vulnerabilities")
			assert.Empty(t, first.Runtime.ImageReport)
			assert.Equal(t, 2, first.Counts.All)
			assert.Equal(t, "uid-deployment-web-nginx/1", first.ObjectVersion)
			require.NotNil(t, first.NextOffset)

			args["offset"] = float64(*first.NextOffset)
			args["object_version"] = first.ObjectVersion
			next := loadedList(t, r, args)
			assert.Equal(t, []string{"CVE-2026-0003/tar"}, entryKeys(next))

			// Never mix pages from paired and workload-only answers.
			res := callLoaded(t, base, args)
			require.True(t, res.IsError)
			assert.Contains(t, resultText(t, res), string(ErrCodeObjectChanged))
			args["object_version"] = "uid-deployment-web-nginx/1,uid-nginx-0001/7"
			res = callLoaded(t, r, args)
			require.True(t, res.IsError)
			assert.Contains(t, resultText(t, res), string(ErrCodeObjectChanged))
		})
	}
}

func TestLoaded_ImageLookupCancellation(t *testing.T) {
	base := newMemReader(completedReport("web", testImageID, loadedCritical))
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"manifest_name": "web"}
	ctx := WithDefaultNamespace(context.Background(), "kubescape")
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		_, err := listVulnerabilitiesInManifest(listErrReader{base, fmt.Errorf("list: %w", cause)})(ctx, req)
		assert.ErrorIs(t, err, cause)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err := listVulnerabilitiesInManifest(listErrReader{base, errors.New("storage is down")})(ctx, req)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestLoaded_FixFromNewerReportOnTie(t *testing.T) {
	imageMatch := loadedCritical
	imageMatch.Vulnerability.Fix.Versions = []string{"3.0.14"}
	early, late := metav1.NewTime(time.Unix(100, 0)), metav1.NewTime(time.Unix(200, 0))
	for _, tc := range []struct {
		name            string
		workload, image metav1.Time
		want            string
	}{
		{"newer workload", late, early, "3.0.13"},
		{"newer image", early, late, "3.0.14"},
		{"same time", early, early, "3.0.13"},
		{"unknown workload time", metav1.Time{}, late, "3.0.13"},
		{"unknown image time", early, metav1.Time{}, "3.0.13"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workload := completedReport("web", testImageID, loadedCritical)
			image := imageReport("nginx", testImageID, "7", imageMatch)
			workload.Spec.Metadata.Report.CreatedAt = tc.workload
			image.Spec.Metadata.Report.CreatedAt = tc.image
			resp := loadedList(t, newMemReader(image, workload), map[string]any{"manifest_name": "web"})
			require.Len(t, resp.Vulnerabilities, 1)
			assert.Equal(t, []string{tc.want}, resp.Vulnerabilities[0].Fix.Versions)
		})
	}
}

func TestLoaded_ObjectVersionCoversBothReports(t *testing.T) {
	image := imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical, idleHigh)
	r := newMemReader(image, completedReport("deployment-web-nginx", testImageID, loadedCritical))
	first := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false, "limit": 1.0})
	require.NotNil(t, first.NextOffset)

	// Same versions: the next page.
	next := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false, "limit": 1.0,
		"offset": float64(*first.NextOffset), "object_version": first.ObjectVersion})
	assert.Len(t, next.Vulnerabilities, 1)

	// A rescan of the image changes its report: OBJECT_CHANGED.
	r.manifests[0].ResourceVersion = "8"
	res := callLoaded(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false, "limit": 1.0,
		"offset": float64(*first.NextOffset), "object_version": first.ObjectVersion})
	require.True(t, res.IsError)
	assert.Contains(t, resultText(t, res), string(ErrCodeObjectChanged))
	assert.Contains(t, resultText(t, res), "uid-deployment-web-nginx/1,uid-nginx-0001/8")
}

func TestLoaded_NotAFilteredReport(t *testing.T) {
	relevancyOff := workloadReport("deployment-api-nginx", testImageID, "", idleHigh)
	relevancyOff.Labels[helpersv1.ContextMetadataKey] = helpersv1.ContextMetadataKeyNonFiltered
	r := newMemReader(imageReport("nginx-0001", testImageID, "7", loadedCritical, idleHigh), relevancyOff)

	for _, name := range []string{"nginx-0001", "deployment-api-nginx"} {
		t.Run(name, func(t *testing.T) {
			// No loaded signal by default, and the answer is unchanged.
			resp := loadedList(t, r, map[string]any{"manifest_name": name})
			assert.Nil(t, resp.Runtime)
			assert.Nil(t, resp.Counts.Loaded)
			for _, v := range resp.Vulnerabilities {
				assert.Empty(t, v.Loaded)
			}
			resp = loadedList(t, r, map[string]any{"manifest_name": name, "loaded_only": false})
			assert.Nil(t, resp.Runtime)

			// loaded_only true says where the signal is.
			res := callLoaded(t, r, map[string]any{"manifest_name": name, "loaded_only": true})
			require.True(t, res.IsError)
			assert.Contains(t, resultText(t, res), "list_vulnerability_manifests with level workload")
		})
	}
}

func TestLoaded_NullIsTheDefault(t *testing.T) {
	r := newMemReader(
		imageReport("nginx-0001", testImageID, "7", loadedCritical, idleHigh),
		completedReport("deployment-web-nginx", testImageID, loadedCritical),
	)
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": nil})
	assert.Equal(t, []string{"CVE-2026-0001/libssl3"}, entryKeys(resp))
	resp = loadedList(t, r, map[string]any{"manifest_name": "nginx-0001", "loaded_only": nil})
	assert.Len(t, resp.Vulnerabilities, 2)
}

func TestLoaded_InvalidArgument(t *testing.T) {
	r := newMemReader(completedReport("deployment-web-nginx", testImageID, loadedCritical))
	res := callLoaded(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": "yes"})
	require.True(t, res.IsError)
	assert.Contains(t, resultText(t, res), "loaded_only must be a boolean")
}

func TestLoaded_NarrowWithOffersLoadedOnly(t *testing.T) {
	r := newMemReader(
		imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical, idleHigh),
		completedReport("deployment-web-nginx", testImageID, loadedCritical),
	)
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false, "limit": 1.0})
	require.NotNil(t, resp.NarrowWith)
	require.NotNil(t, resp.NarrowWith.LoadedOnly)
	assert.Equal(t, 1, *resp.NarrowWith.LoadedOnly)
	// With the other filters set, loaded_only counts on top of them.
	resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false, "min_severity": "Critical", "limit": 1.0})
	require.NotNil(t, resp.NarrowWith)
	assert.Equal(t, 1, *resp.NarrowWith.LoadedOnly)
	// Already loaded only: nothing more to offer for it.
	resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "limit": 1.0})
	assert.Nil(t, resp.NarrowWith)
}

// mavenParser is CVE-2026-0010 in a Maven package named parser, version 1.0,
// in the group given by purlGroup; an empty purlGroup leaves the PURL out.
func mavenParser(purlGroup string) v1beta1.Match {
	m := vulnMatch("CVE-2026-0010", "Critical", "parser", "1.0", "fixed", "1.1")
	m.Artifact.Type = "java-archive"
	if purlGroup != "" {
		m.Artifact.PURL = "pkg:maven/" + purlGroup + "/parser@1.0"
	}
	return m
}

// Two Maven packages share the CVE, name, version and type but not the PURL.
// Only the one in the filtered report is loaded, and the default loaded_only
// answer lists and counts only it.
func TestLoaded_PackagesThatDifferOnlyByPURL(t *testing.T) {
	first, second := mavenParser("org.first"), mavenParser("org.second")
	r := newMemReader(
		imageReport("app-0001", testImageID, "7", first, second),
		completedReport("deployment-web-app", testImageID, first),
	)

	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-app"})
	require.Len(t, resp.Vulnerabilities, 1)
	assert.Equal(t, first.Artifact.PURL, resp.Vulnerabilities[0].PURL)
	assert.Equal(t, "yes", resp.Vulnerabilities[0].Loaded)
	assert.Equal(t, 2, resp.Counts.All)
	assert.Equal(t, 1, *resp.Counts.Loaded)
	assert.Equal(t, 1, *resp.Counts.BySeverity["Critical"].Loaded)

	resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-app", "loaded_only": false})
	byPURL := map[string]string{}
	for _, v := range resp.Vulnerabilities {
		byPURL[v.PURL] = v.Loaded
	}
	assert.Equal(t, map[string]string{first.Artifact.PURL: "yes", second.Artifact.PURL: "no"}, byPURL)
}

// When one report has a PURL for the package and the other has none, which
// package the filtered report means cannot be told: the image's entries are
// unknown, never yes, even with profiling complete.
func TestLoaded_MissingPURLIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name            string
		image, filtered []v1beta1.Match
	}{
		{"filtered report without PURL", []v1beta1.Match{mavenParser("org.first"), mavenParser("org.second")}, []v1beta1.Match{mavenParser("")}},
		{"image report without PURL", []v1beta1.Match{mavenParser("")}, []v1beta1.Match{mavenParser("org.first")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMemReader(
				imageReport("app-0001", testImageID, "7", tc.image...),
				completedReport("deployment-web-app", testImageID, tc.filtered...),
			)
			resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-app", "loaded_only": false})
			for _, v := range resp.Vulnerabilities {
				if v.PURL == tc.filtered[0].Artifact.PURL {
					assert.Equal(t, "yes", v.Loaded, "the filtered report's own entry")
					continue
				}
				assert.Equal(t, "unknown", v.Loaded, v.PURL)
			}
			// The default answer keeps only the filtered report's own entry.
			resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-app"})
			require.Len(t, resp.Vulnerabilities, 1)
			assert.Equal(t, tc.filtered[0].Artifact.PURL, resp.Vulnerabilities[0].PURL)
		})
	}
}

// After a rescan with a newer scanner, the image report may write a loaded
// package's PURL differently from the older filtered report. The filtered
// report's PURL is then not in the image report, so it is not known to be
// another package: unknown, not no.
func TestLoaded_PURLWrittenDifferentlyIsUnknown(t *testing.T) {
	old, rescanned := loadedCritical, loadedCritical
	old.Artifact.PURL = "pkg:deb/debian/libssl3@3.0.11?arch=amd64"
	rescanned.Artifact.PURL = "pkg:deb/debian/libssl3@3.0.11?arch=amd64&distro=debian-12"
	r := newMemReader(
		imageReport("nginx-0001", testImageID, "8", rescanned, idleHigh),
		completedReport("deployment-web-nginx", testImageID, old),
	)
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	byPURL := map[string]string{}
	for _, v := range resp.Vulnerabilities {
		byPURL[v.ID+" "+v.PURL] = v.Loaded
	}
	assert.Equal(t, map[string]string{
		"CVE-2026-0001 " + old.Artifact.PURL:       "yes",
		"CVE-2026-0001 " + rescanned.Artifact.PURL: "unknown",
		"CVE-2026-0003 ":                           "no",
	}, byPURL)
}

func TestLoaded_ReportFromALearningProfileIsUnknown(t *testing.T) {
	// node-agent sets completion "complete" as soon as it starts watching a
	// container, and kubevuln makes filtered reports from learning profiles
	// too: unless the report says it was made from a completed profile, a
	// package not in it may just not have been loaded yet.
	for name, annotations := range map[string]map[string]string{
		"learning":                  {helpersv1.CompletionMetadataKey: helpersv1.Full, profileStatusAnnotation: helpersv1.Learning},
		"initializing":              {helpersv1.CompletionMetadataKey: helpersv1.Full, profileStatusAnnotation: helpersv1.Initializing},
		"profile status not stated": {helpersv1.CompletionMetadataKey: helpersv1.Full},
		"completed, not from start": {helpersv1.CompletionMetadataKey: helpersv1.Partial, profileStatusAnnotation: helpersv1.Completed},
	} {
		t.Run(name, func(t *testing.T) {
			filtered := workloadReport("deployment-web-nginx", testImageID, "", loadedCritical)
			maps.Copy(filtered.Annotations, annotations)
			r := newMemReader(imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical, idleHigh), filtered)
			// The container's profile has completed since: the report was
			// still made while it was learning, so it does not count.
			r.profiles = []v1beta1.ContainerProfile{{ObjectMeta: metav1.ObjectMeta{
				Name: "deployment-web-nginx", Namespace: "shop",
				Annotations: map[string]string{helpersv1.StatusMetadataKey: helpersv1.Completed, helpersv1.CompletionMetadataKey: helpersv1.Full},
			}}}
			resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
			assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0002/libxml2": "unknown", "CVE-2026-0003/tar": "unknown"}, loadedStates(resp))
			require.NotNil(t, resp.Runtime)
			assert.False(t, resp.Runtime.ProfilingComplete)
		})
	}
}

// namespaceDefaultingReader reads namespace "" as "kubescape", as the
// kubescape CLI's reader does: the CLI serves these tools without an
// endpoint URL, so a call without namespace reaches the tool with "".
type namespaceDefaultingReader struct{ *memReader }

func (r namespaceDefaultingReader) GetVulnerabilityManifest(ctx context.Context, namespace, name string) (*v1beta1.VulnerabilityManifest, error) {
	if namespace == "" {
		namespace = "kubescape"
	}
	return r.memReader.GetVulnerabilityManifest(ctx, namespace, name)
}

// The errors name the manifest by the namespace it was read from, also when
// the call left namespace out and no default namespace is set.
func TestLoaded_ErrorsNameTheManifestsNamespace(t *testing.T) {
	r := namespaceDefaultingReader{newMemReader(
		imageReport("nginx-0001", testImageID, "7", loadedCritical, idleCritical),
		completedReport("deployment-web-nginx", testImageID, loadedCritical),
	)}
	call := func(args map[string]any) ToolError {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = "list_vulnerabilities_in_manifest"
		req.Params.Arguments = args
		res, err := listVulnerabilitiesInManifest(r)(context.Background(), req)
		require.NoError(t, err)
		return toolErrorOf(t, res)
	}

	te := call(map[string]any{"manifest_name": "nginx-0001", "loaded_only": true})
	assert.Equal(t, ErrCodeInvalidArgument, te.Code)
	assert.Contains(t, te.Message, "vulnerability manifest kubescape/nginx-0001 is not a workload's filtered report")

	te = call(map[string]any{"manifest_name": "deployment-web-nginx", "object_version": "stale"})
	assert.Equal(t, ErrCodeObjectChanged, te.Code)
	assert.Contains(t, te.Message, "vulnerability manifest kubescape/deployment-web-nginx or its image's full report changed")
}
