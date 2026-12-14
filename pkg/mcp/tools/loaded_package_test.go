package tools

import (
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/stretchr/testify/assert"
)

// scannedWith is report m as a scanner and vulnerability database of the given
// versions made it.
func scannedWith(m v1beta1.VulnerabilityManifest, scanner, database string) v1beta1.VulnerabilityManifest {
	m.Spec.Metadata.Tool = v1beta1.VulnerabilityManifestToolMeta{Name: "grype", Version: scanner, DatabaseVersion: database}
	return m
}

// newInLoaded is a CVE that a newer database added for libssl3, the package of
// loadedCritical.
var newInLoaded = vulnMatch("CVE-2026-0004", "High", "libssl3", "3.0.11", "fixed", "3.0.14")

func TestLoaded_NewCVEInALoadedPackageIsLoaded(t *testing.T) {
	// After a database update, the next scan of any workload with the image
	// renews the image's report; this workload's filtered report is older.
	r := newMemReader(
		scannedWith(imageReport("nginx-0001", testImageID, "8", loadedCritical, newInLoaded, idleHigh), "v0.121.0", "v6.0.2-2026-12-11"),
		scannedWith(completedReport("deployment-web-nginx", testImageID, loadedCritical), "v0.121.0", "v6.0.2-2026-12-10"),
	)

	// The default answer, loaded entries only, has the new CVE.
	resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx"})
	assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0004/libssl3": "yes"}, loadedStates(resp))
	assert.Equal(t, 3, resp.Counts.All)
	assert.Equal(t, 2, *resp.Counts.Loaded)
	assert.Contains(t, resp.Runtime.Note, "v6.0.2-2026-12-10")
	assert.Contains(t, resp.Runtime.Note, "v6.0.2-2026-12-11")

	// tar may be loaded too: the older database may have had nothing for it.
	resp = loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
	assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0004/libssl3": "yes", "CVE-2026-0003/tar": "unknown"}, loadedStates(resp))
}

func TestLoaded_NotLoadedNeedsReportsFromTheSameScanSetup(t *testing.T) {
	type tool struct{ scanner, database string }
	current := tool{"v0.121.0", "v6.0.2-2026-12-11"}
	for _, tc := range []struct {
		name            string
		image, workload tool
		want            string
	}{
		{"same versions", current, current, "no"},
		{"neither report records versions", tool{}, tool{}, "no"},
		{"image report from a newer database", current, tool{"v0.121.0", "v6.0.2-2026-12-10"}, "unknown"},
		{"workload report from a newer database", tool{"v0.121.0", "v6.0.2-2026-12-10"}, current, "unknown"},
		{"another scanner version", current, tool{"v0.120.0", "v6.0.2-2026-12-11"}, "unknown"},
		{"workload report without a database version", current, tool{"v0.121.0", ""}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMemReader(
				scannedWith(imageReport("nginx-0001", testImageID, "8", loadedCritical, idleHigh), tc.image.scanner, tc.image.database),
				scannedWith(completedReport("deployment-web-nginx", testImageID, loadedCritical), tc.workload.scanner, tc.workload.database),
			)
			resp := loadedList(t, r, map[string]any{"manifest_name": "deployment-web-nginx", "loaded_only": false})
			assert.Equal(t, map[string]string{"CVE-2026-0001/libssl3": "yes", "CVE-2026-0003/tar": tc.want}, loadedStates(resp))
			if tc.want == "no" {
				assert.Empty(t, resp.Runtime.Note)
			} else {
				assert.Contains(t, resp.Runtime.Note, "different scans")
			}
		})
	}
}
