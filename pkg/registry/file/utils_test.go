package file

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubescape/go-logger"
	helpers2 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/storage"
)

func Test_wlidWithoutClusterName(t *testing.T) {
	tests := []struct {
		name string
		wlid string
		want string
	}{
		{
			name: "wlid with cluster name",
			wlid: "wlid://cluster-docker-desktop/namespace-default/deployment-nginx-deployment",
			want: "namespace-default/deployment-nginx-deployment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wlidWithoutClusterName(tt.wlid)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUnmarshalPartialObjectMetadata(t *testing.T) {
	b := []byte(`{"name":"pod-nginx-nginx","namespace":"default","uid":"b0db5ba1-7011-451b-97cd-e259b5635392","resourceVersion":"1","creationTimestamp":"2025-02-10T16:43:26Z","labels":{"kubescape.io/context":"filtered","kubescape.io/image-id":"docker-io-library-nginx-sha256-91734281c0ebfc6f1aea979cffeed507","kubescape.io/image-name":"docker-io-library-nginx","kubescape.io/workload-api-group":"","kubescape.io/workload-api-version":"v1","kubescape.io/workload-container-name":"nginx","kubescape.io/workload-kind":"pod","kubescape.io/workload-name":"nginx","kubescape.io/workload-namespace":"default"},"annotations":{"kubescape.io/image-id":"docker.io/library/nginx@sha256:91734281c0ebfc6f1aea979cffeed5079cfe786228a71cc6f1f46a228cde6e34","kubescape.io/image-tag":"docker.io/library/nginx:latest","kubescape.io/resource-size":"3898615","kubescape.io/scan-id":"pod-nginx-nginx-1ba5-4aaf-v1-13-0-v0-81-0","kubescape.io/status":"ready","kubescape.io/sync-checksum":"9d6a1a104eab8a29f0ce05e2bab2cafecb2a8067a26ae33b41b896ba435cef2c","kubescape.io/timestamp":"1739195147","kubescape.io/wlid":"wlid://cluster-kind-kind/namespace-default/pod-nginx","kubescape.io/workload-container-name":"nginx"},"Spec":{"Severities":{"Critical":{"All":0,"Relevant":0},"High":{"All":0,"Relevant":0},"Medium":{"All":0,"Relevant":0},"Low":{"All":0,"Relevant":0},"Negligible":{"All":0,"Relevant":0},"Unknown":{"All":0,"Relevant":0}},"Vulnerabilities":{"ImageVulnerabilitiesObj":{"Namespace":"","Name":"","Kind":""},"WorkloadVulnerabilitiesObj":{"Namespace":"","Name":"","Kind":""}}},"Status":{}}`)
	metadata := &PartialObjectMetadata{}
	err := json.Unmarshal(b, metadata)
	assert.NoError(t, err)
	assert.Equal(t, "pod-nginx-nginx", metadata.Name)
	assert.Equal(t, "default", metadata.Namespace)
	assert.Equal(t, "1", metadata.ResourceVersion)
	assert.Equal(t, int64(1739205806), metadata.CreationTimestamp.Unix())
}

func Test_isHostOrNode(t *testing.T) {
	tests := []struct {
		name     string
		metadata *metav1.ObjectMeta
		want     bool
	}{
		{
			name: "Host artifact type",
			metadata: &metav1.ObjectMeta{
				Labels: map[string]string{
					helpers2.ArtifactTypeMetadataKey: helpers2.HostArtifactType,
				},
			},
			want: true,
		},
		{
			name: "Node artifact type",
			metadata: &metav1.ObjectMeta{
				Labels: map[string]string{
					helpers2.ArtifactTypeMetadataKey: helpers2.NodeArtifactType,
				},
			},
			want: true,
		},
		{
			name: "Other artifact type",
			metadata: &metav1.ObjectMeta{
				Labels: map[string]string{
					helpers2.ArtifactTypeMetadataKey: helpers2.ImageArtifactType,
				},
			},
			want: false,
		},
		{
			name: "No artifact type label",
			metadata: &metav1.ObjectMeta{
				Labels: map[string]string{},
			},
			want: false,
		},
		{
			name:     "Nil metadata",
			metadata: nil,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isHostOrNode(tt.metadata)
			assert.Equal(t, tt.want, got)
		})
	}
}

var errDecode = errors.New("cannot decode")

// undecodableObject is a destination that JSON cannot be decoded into.
type undecodableObject struct {
	softwarecomposition.ConfigurationScanSummary
}

func (*undecodableObject) UnmarshalJSON([]byte) error { return errDecode }

// TestGeneratedObjectsJSONConversion checks that the storages of the generated
// objects fill the object of the caller, and that they return and log a failed
// conversion.
func TestGeneratedObjectsJSONConversion(t *testing.T) {
	const prefix = "/spdx.softwarecomposition.kubescape.io/"
	realStorage, networkPolicies, pool := newGNPTestStorage(t)
	t.Cleanup(func() { _ = pool.Close() })
	for key, obj := range map[string]runtime.Object{
		"workloadconfigurationscansummaries/kubescape/nginx": &softwarecomposition.WorkloadConfigurationScanSummary{ObjectMeta: metav1.ObjectMeta{Name: "nginx", Namespace: "kubescape"}},
		"vulnerabilitymanifestsummaries/kubescape/nginx":     &softwarecomposition.VulnerabilityManifestSummary{ObjectMeta: metav1.ObjectMeta{Name: "nginx", Namespace: "kubescape"}},
		"containerprofiles/kubescape/nginx":                  makeContainerProfile("Deployment", "nginx", "nginx", "nginx", "10.0.0.1", 80),
	} {
		require.NoError(t, realStorage.Create(t.Context(), prefix+key, obj, nil, 0))
	}

	tests := []struct {
		kind    string
		storage storage.Interface
		getKey  string
		listKey string
		object  runtime.Object
		list    runtime.Object
		want    string // name of the generated object
	}{
		{
			kind:    "ConfigurationScanSummary",
			storage: NewConfigurationScanSummaryStorage(realStorage),
			getKey:  prefix + "configurationscansummaries/kubescape",
			listKey: prefix + "configurationscansummaries",
			object:  &softwarecomposition.ConfigurationScanSummary{},
			list:    &softwarecomposition.ConfigurationScanSummaryList{},
			want:    "kubescape",
		},
		{
			kind:    "VulnerabilitySummary",
			storage: NewVulnerabilitySummaryStorage(realStorage),
			getKey:  prefix + "vulnerabilitysummaries/kubescape",
			listKey: prefix + "vulnerabilitysummaries",
			object:  &softwarecomposition.VulnerabilitySummary{},
			list:    &softwarecomposition.VulnerabilitySummaryList{},
			want:    "kubescape",
		},
		{
			kind:    "GeneratedNetworkPolicy",
			storage: networkPolicies,
			getKey:  prefix + "generatednetworkpolicies/kubescape/deployment-nginx",
			listKey: prefix + "generatednetworkpolicies/kubescape",
			object:  &softwarecomposition.GeneratedNetworkPolicy{},
			list:    &softwarecomposition.GeneratedNetworkPolicyList{},
			want:    "deployment-nginx",
		},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			require.NoError(t, tt.storage.Get(t.Context(), tt.getKey, storage.GetOptions{}, tt.object))
			object, err := meta.Accessor(tt.object)
			require.NoError(t, err)
			assert.Equal(t, tt.want, object.GetName())
			assert.Equal(t, StorageV1Beta1ApiVersion, tt.object.GetObjectKind().GroupVersionKind().GroupVersion().String())

			require.NoError(t, tt.storage.GetList(t.Context(), tt.listKey, storage.ListOptions{}, tt.list))
			items, err := meta.ExtractList(tt.list)
			require.NoError(t, err)
			require.Len(t, items, 1)
			object, err = meta.Accessor(items[0])
			require.NoError(t, err)
			assert.Equal(t, tt.want, object.GetName())
			assert.Equal(t, StorageV1Beta1ApiVersion, tt.list.GetObjectKind().GroupVersionKind().GroupVersion().String())

			logged := captureLog(t, func() {
				assert.ErrorIs(t, tt.storage.Get(t.Context(), tt.getKey, storage.GetOptions{}, &undecodableObject{}), errDecode)
			})
			assert.Contains(t, logged, "json unmarshal failed")
			assert.Contains(t, logged, tt.getKey)

			logged = captureLog(t, func() {
				assert.ErrorIs(t, tt.storage.GetList(t.Context(), tt.listKey, storage.ListOptions{}, &undecodableObject{}), errDecode)
			})
			assert.Contains(t, logged, "json unmarshal failed")
			assert.Contains(t, logged, tt.listKey)
		})
	}
}

func TestCopyAsJSON_MarshalError(t *testing.T) {
	dst := &softwarecomposition.ConfigurationScanSummary{}
	logged := captureLog(t, func() {
		assert.Error(t, copyAsJSON(t.Context(), "the-key", make(chan int), dst))
	})
	assert.Contains(t, logged, "json marshal failed")
	assert.Contains(t, logged, "the-key")
	assert.Equal(t, &softwarecomposition.ConfigurationScanSummary{}, dst)
}

// captureLog returns what run writes to the log.
func captureLog(t *testing.T, run func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "log"))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	previous := logger.L().GetWriter()
	logger.L().SetWriter(file)
	defer logger.L().SetWriter(previous)
	run()
	content, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(content)
}
