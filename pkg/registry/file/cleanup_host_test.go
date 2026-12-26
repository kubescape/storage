package file

import (
	"crypto/sha256"
	"fmt"
	"testing"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestHostScanCleanupKeepsAmbiguousOwners(t *testing.T) {
	hosts := newHostResources(nil)
	for _, kind := range []string{"vulnerabilitymanifests", "sbomsyftfiltereds"} {
		for _, tc := range []struct {
			name   string
			change func(*metav1.ObjectMeta)
		}{
			{"missing WLID", func(m *metav1.ObjectMeta) { m.Annotations = nil }},
			{"malformed WLID", func(m *metav1.ObjectMeta) { m.Annotations[helpersv1.WlidMetadataKey] += "/extra" }},
			{"different host", func(m *metav1.ObjectMeta) {
				m.Annotations[helpersv1.WlidMetadataKey] = "wlid://cluster-test/namespace-host/host-worker-2"
			}},
			{"missing inventory", func(m *metav1.ObjectMeta) { delete(m.Labels, "kubescape.io/host") }},
			{"missing node label", func(m *metav1.ObjectMeta) { delete(m.Labels, "kubescape.io/node-name") }},
			{"unhashed labels", func(m *metav1.ObjectMeta) {
				m.Labels["kubescape.io/host"], m.Labels["kubescape.io/node-name"] = "worker-1", "worker-1"
			}},
			{"conflicting labels", func(m *metav1.ObjectMeta) { m.Labels["kubescape.io/node-name"] = "other" }},
			{"legacy node", func(m *metav1.ObjectMeta) { m.Labels[helpersv1.ArtifactTypeMetadataKey] = helpersv1.NodeArtifactType }},
			{"missing type", func(m *metav1.ObjectMeta) { delete(m.Labels, helpersv1.ArtifactTypeMetadataKey) }},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				meta := hostCleanupMetadata(kind, "kubescape", "host-scan")
				tc.change(&meta)
				handled, remove := hostResourceCleanupDecision(kind, &meta, hosts)
				require.True(t, handled, "must not fall through to pod or image cleanup")
				require.False(t, remove)
			})
		}
	}
}

func TestHostResourceCleanupDecision(t *testing.T) {
	const nodeName = "worker.with.dots.and-a-name-longer-than-thirty-characters"
	const machineID = "0123456789abcdef0123456789abcdef"
	nodes := []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: nodeName}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{MachineID: machineID}}}}
	snapshot := newHostResources(nodes)
	sbom := func(id string) *metav1.ObjectMeta {
		sum := sha256.Sum256([]byte(id))
		return &metav1.ObjectMeta{Labels: map[string]string{"kubescape.io/host": fmt.Sprintf("truncated-sanitized-name-%x", sum[:16])}}
	}
	posture := func(wlid string) *metav1.ObjectMeta {
		return &metav1.ObjectMeta{Annotations: map[string]string{"kubescape.io/wlid": wlid}}
	}
	profile := func(id string) *metav1.ObjectMeta {
		return &metav1.ObjectMeta{Labels: map[string]string{"kubescape.io/workload-kind": "Node", "kubescape.io/workload-namespace": "host"}, Annotations: map[string]string{"kubescape.io/wlid": "wlid://cluster-unknown/namespace-host/host-" + id}}
	}
	summary := func(owner string) *metav1.ObjectMeta {
		return &metav1.ObjectMeta{Annotations: map[string]string{"kubescape.io/wlid": "wlid://cluster-unknown/" + owner, "kubescape.io/workload-container-name": "host"}}
	}
	for _, tc := range []struct {
		name, kind      string
		meta            *metav1.ObjectMeta
		hosts           *hostResources
		handled, remove bool
	}{
		{"hashed node name", "sbomsyfts", sbom(nodeName), snapshot, true, false},
		{"hashed machine id", "sbomsyfts", sbom(machineID), snapshot, true, false},
		{"orphan sbom", "sbomsyfts", sbom("deleted"), snapshot, true, true},
		{"node profile", ContainerProfileKind, profile(nodeName), snapshot, true, false},
		{"machine id profile", ContainerProfileKind, profile(machineID), snapshot, true, false},
		{"orphan profile", ContainerProfileKind, profile("deleted"), snapshot, true, true},
		{"empty cluster", "sbomsyfts", sbom(nodeName), newHostResources(nil), true, true},
		{"discovery unavailable", "sbomsyfts", sbom(nodeName), nil, true, false},
		{"profile discovery unavailable", ContainerProfileKind, profile(nodeName), nil, true, false},
		{"incomplete identity", "sbomsyfts", sbom(machineID), newHostResources([]corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}}), true, false},
		{"missing owner", ContainerProfileKind, profile(""), snapshot, true, false},
		{"malformed owner", ContainerProfileKind, profile("foo/bar"), snapshot, true, false},
		{"malformed host label", "sbomsyfts", &metav1.ObjectMeta{Labels: map[string]string{"kubescape.io/host": "unknown"}}, snapshot, true, false},
		{"legacy host", "sbomsyfts", &metav1.ObjectMeta{Labels: map[string]string{"kubescape.io/sbom-type": "host"}}, snapshot, true, false},
		{"ordinary image", "sbomsyfts", &metav1.ObjectMeta{}, snapshot, false, false},
		{"ordinary profile", ContainerProfileKind, &metav1.ObjectMeta{Labels: map[string]string{"kubescape.io/workload-kind": "Pod"}}, snapshot, false, false},
		{"host summary", "vulnerabilitymanifestsummaries", summary("namespace-host/host-" + nodeName), snapshot, true, false},
		{"machine id summary", "vulnerabilitymanifestsummaries", summary("namespace-host/host-" + machineID), snapshot, true, false},
		{"orphan host summary", "vulnerabilitymanifestsummaries", summary("namespace-host/host-deleted"), snapshot, true, true},
		{"summary discovery unavailable", "vulnerabilitymanifestsummaries", summary("namespace-host/host-deleted"), nil, true, false},
		{"summary incomplete identity", "vulnerabilitymanifestsummaries", summary("namespace-host/host-" + machineID), newHostResources([]corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}}), true, false},
		{"summary missing owner", "vulnerabilitymanifestsummaries", summary("namespace-host/host-"), snapshot, true, false},
		{"summary malformed owner", "vulnerabilitymanifestsummaries", summary("namespace-host/host-foo/bar"), snapshot, true, false},
		{"summary of a workload in a namespace called host", "vulnerabilitymanifestsummaries", summary("namespace-host/deployment-app"), snapshot, false, false},
		{"summary without wlid", "vulnerabilitymanifestsummaries", &metav1.ObjectMeta{}, snapshot, false, false},
		{"other kind", "applicationprofiles", profile(nodeName), snapshot, false, false},
		{"node posture scan", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-/node-" + nodeName), snapshot, true, false},
		{"node posture summary", "workloadconfigurationscansummaries", posture("wlid://cluster-test/namespace-/node-" + nodeName), snapshot, true, false},
		{"orphan node posture scan", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-/node-deleted"), snapshot, true, true},
		{"orphan node posture summary", "workloadconfigurationscansummaries", posture("wlid://cluster-test/namespace-/node-deleted"), snapshot, true, true},
		{"machine id is not a node name", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-/node-" + machineID), snapshot, true, true},
		{"node posture without machine ids", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-/node-" + nodeName), newHostResources([]corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}}), true, false},
		{"node posture discovery unavailable", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-/node-deleted"), nil, true, false},
		{"malformed node posture", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-/node-a/b"), snapshot, false, false},
		{"pod posture", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-default/pod-deleted"), snapshot, false, false},
		{"secret posture", "workloadconfigurationscans", posture("wlid://cluster-test/namespace-default/secret-deleted"), snapshot, false, false},
		{"posture without wlid", "workloadconfigurationscans", &metav1.ObjectMeta{}, snapshot, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handled, remove := hostResourceCleanupDecision(tc.kind, tc.meta, tc.hosts)
			require.Equal(t, tc.handled, handled)
			require.Equal(t, tc.remove, remove)
		})
	}
}
