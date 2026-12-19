package file

import (
	"context"
	"testing"

	"github.com/armosec/armoapi-go/armotypes"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/install"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/storage"
)

func TestScopedContainerProfileMetadataIdentity(t *testing.T) {
	for _, backend := range []string{"legacy", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			var store storage.Interface
			if backend == "sqlite" {
				store = newObjectStoreEnv(t).store
			} else {
				pool := NewTestPool(t.TempDir())
				t.Cleanup(func() { require.NoError(t, pool.Close()) })
				scheme := runtime.NewScheme()
				install.Install(scheme)
				store = NewStorageImpl(afero.NewMemMapFs(), DefaultStorageRoot, pool, nil, scheme)
			}
			for _, hostType := range []armotypes.HostType{armotypes.HostTypeEcsEc2, armotypes.HostTypeEc2} {
				t.Run(string(hostType), func(t *testing.T) {
					profiles := []struct {
						scope, name, label string
					}{
						{"alpha", "web", "web-alpha"},
						{"alpha", "worker", "worker-alpha"},
						{"beta", "web", "web-beta"},
					}
					keys := make([]string, 0, len(profiles))
					for _, p := range profiles {
						scope := armotypes.ProfileScope{
							HostType: hostType, CloudAccountIdentifier: "demo-account",
							Region: "demo-region", Cluster: string(hostType) + "-" + p.scope,
							HostID: string(hostType) + "-" + p.scope,
						}
						key := BuildContainerProfileKey(armotypes.ProfileIdentifier{ProfileScope: scope, Name: p.name}, ContainerProfileKind)
						keys = append(keys, key)
						profile := &softwarecomposition.ContainerProfile{ObjectMeta: metav1.ObjectMeta{
							Name: p.name, Namespace: "demo", Labels: map[string]string{"fixture": p.label},
						}}
						if !assert.NoError(t, store.Create(ctx, key, profile, nil, 0), "create %s", p.label) {
							continue
						}
					}
					getMetadata := func(key string) (string, error) {
						var profile softwarecomposition.ContainerProfile
						err := store.Get(ctx, key, storage.GetOptions{ResourceVersion: softwarecomposition.ResourceVersionMetadata}, &profile)
						return profile.Labels["fixture"], err
					}
					for i, key := range keys {
						label, err := getMetadata(key)
						require.NoError(t, err)
						assert.Equal(t, profiles[i].label, label)
					}
					var deleted softwarecomposition.ContainerProfile
					require.NoError(t, store.Delete(ctx, keys[1], &deleted, nil, nil, nil, storage.DeleteOptions{}))
					_, err := getMetadata(keys[1])
					assert.True(t, storage.IsNotFound(err), "deleted profile lookup: %v", err)
					for _, i := range []int{0, 2} {
						label, err := getMetadata(keys[i])
						assert.NoError(t, err)
						assert.Equal(t, profiles[i].label, label)
					}
				})
			}
		})
	}
}

// A pre-fix database can still have its old account/region row and the
// original payload file. A read must not return that ambiguous row as an exact
// match, but a rollback export must not destroy the surviving legacy file.
func TestExportKeepsScopedProfileWithAmbiguousLegacyMetadata(t *testing.T) {
	e := newMigrationEnv(t, afero.NewMemMapFs())
	id := armotypes.ProfileIdentifier{
		ProfileScope: armotypes.ProfileScope{
			HostType: armotypes.HostTypeEcsEc2, Cluster: "demo-cluster",
			CloudAccountIdentifier: "demo-account", Region: "demo-region",
		},
		Name: "legacy-profile",
	}
	key := BuildContainerProfileKey(id, ContainerProfileKind)
	require.NoError(t, e.legacy.Create(e.ctx, key, e.plain(id.Name), nil, 0))
	// Move the new exact row to the location used by the old implementation.
	_, _, kind, _, account, region := K8sPathToKeys(key)
	legacyKey := K8sKeysToPath("", softwarecomposition.GroupName, kind, "", account, region)
	raw, err := ReadMetadata(e.fixture, key)
	require.NoError(t, err)
	require.NoError(t, WriteJSON(e.fixture, legacyKey, raw))
	require.NoError(t, DeleteMetadata(e.fixture, key, nil))
	_, err = ReadMetadata(e.fixture, key)
	require.ErrorIs(t, err, ErrMetadataNotFound)

	require.Zero(t, e.export(ContainerProfileExportOptions{}).StaleFilesRemoved)
	got, err := e.storeGetLegacy(key)
	require.NoError(t, err)
	assert.Equal(t, id.Name, got.Name)
}
