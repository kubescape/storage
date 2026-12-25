package file

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// A nil snapshot means discovery failed, not that the cluster has no nodes.
type hostResources struct {
	ids    map[string]struct{}
	hashes map[string]struct{}
	// Node names only, for records that name the Node object itself.
	names map[string]struct{}
	// Missing node identities make ownership impossible to rule out.
	incomplete bool
}

func newHostResources(nodes []corev1.Node) *hostResources {
	h := &hostResources{ids: make(map[string]struct{}), hashes: make(map[string]struct{}), names: make(map[string]struct{})}
	for _, node := range nodes {
		h.names[node.Name] = struct{}{}
		if node.Name == "" || node.Status.NodeInfo.MachineID == "" {
			h.incomplete = true
		}
		// Node-agent falls back to /etc/machine-id when NODE_NAME is absent.
		for _, id := range []string{node.Name, node.Status.NodeInfo.MachineID} {
			if id == "" {
				continue
			}
			h.ids[id] = struct{}{}
			h.hashes[hostIDHash(id)] = struct{}{}
		}
	}
	return h
}

func hostIDHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

// kubevuln copies both inventory labels onto host manifests and filtered
// SBOMs. Their readable prefix can be truncated, so check the hash against
// the raw host ID in the scan WLID before using it to prove an orphan.
func hostScanCleanupDecision(metadata *metav1.ObjectMeta, hosts *hostResources) (handled, remove bool) {
	wlid := metadata.Annotations[helpersv1.WlidMetadataKey]
	label, hasHost := metadata.Labels["kubescape.io/host"]
	const marker = "/namespace-host/host-"
	if !isHostOrNode(metadata) && !hasHost && !strings.Contains(wlid, marker) {
		return false, false
	}
	if hosts == nil || hosts.incomplete || metadata.Labels[helpersv1.ArtifactTypeMetadataKey] != helpersv1.HostArtifactType {
		return true, false
	}
	if label == "" || label != metadata.Labels["kubescape.io/node-name"] {
		return true, false
	}
	rest, ok := strings.CutPrefix(wlid, "wlid://cluster-")
	cluster, id, found := strings.Cut(rest, marker)
	if !ok || !found || cluster == "" || strings.Contains(cluster, "/") || len(validation.IsDNS1123Subdomain(id)) != 0 {
		return true, false
	}
	if _, live := hosts.ids[id]; live {
		return true, false
	}
	i := strings.LastIndexByte(label, '-')
	return true, i > 0 && label[i+1:] == hostIDHash(id)
}

// hostResourceCleanupDecision runs before pod/image cleanup rules. Unknown
// ownership is retained; only a successful Node snapshot can prove an orphan.
func hostResourceCleanupDecision(kind string, metadata *metav1.ObjectMeta, hosts *hostResources) (handled, remove bool) {
	if metadata == nil {
		return false, false
	}
	if kind == "vulnerabilitymanifests" || kind == "sbomsyftfiltereds" {
		return hostScanCleanupDecision(metadata, hosts)
	}
	if kind == "sbomsyfts" {
		// Preserve the existing exemption for legacy artifacts.
		if isHostOrNode(metadata) {
			return true, false
		}
		if label, ok := metadata.Labels["kubescape.io/host"]; ok {
			if hosts == nil || hosts.incomplete {
				return true, false
			}
			// Successful host SBOMs retain a sanitized name and a hash of the
			// raw host ID. Compare the hash without reconstructing the lossy name.
			if _, exists := hosts.ids[label]; exists {
				return true, false
			}
			i := strings.LastIndexByte(label, '-')
			if i <= 0 {
				return true, false
			}
			suffix := label[i+1:]
			if len(suffix) != 32 {
				return true, false
			}
			if _, err := hex.DecodeString(suffix); err != nil {
				return true, false
			}
			_, exists := hosts.hashes[suffix]
			return true, !exists
		}
	}
	hostProfile := IsContainerProfileKind(kind) && metadata.Labels["kubescape.io/workload-kind"] == "Node" && metadata.Labels["kubescape.io/workload-namespace"] == "host"
	// The summary of a host scan names its host only in the wlid. No pod or
	// workload has that wlid, so deleteByWlidAndContainer would always remove it.
	hostSummary := kind == "vulnerabilitymanifestsummaries" && strings.Contains(metadata.Annotations[helpersv1.WlidMetadataKey], "/namespace-host/host-")
	if hostProfile || hostSummary {
		if hosts == nil || hosts.incomplete {
			return true, false
		}
		wlid := metadata.Annotations[helpersv1.WlidMetadataKey]
		_, id, found := strings.Cut(wlid, "/namespace-host/host-")
		if !strings.HasPrefix(wlid, "wlid://cluster-") || !found || id == "" || strings.Contains(id, "/") {
			return true, false
		}
		_, exists := hosts.ids[id]
		return true, !exists
	}
	if kind == "workloadconfigurationscans" || kind == "workloadconfigurationscansummaries" {
		// Posture records of a Node are named after the Node object, so the
		// node list alone proves an orphan. Other cluster-scoped kinds are
		// left to deleteByWlid, which keeps them.
		wlid := metadata.Annotations[helpersv1.WlidMetadataKey]
		name, found := strings.CutPrefix(wlidWithoutClusterName(wlid), "namespace-/node-")
		if !strings.HasPrefix(wlid, "wlid://cluster-") || !found || name == "" || strings.Contains(name, "/") {
			return false, false
		}
		if hosts == nil {
			return true, false
		}
		_, exists := hosts.names[name]
		return true, !exists
	}
	return false, false
}
