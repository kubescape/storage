package file

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/armosec/armoapi-go/armotypes"
	profilelabels "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/install"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/storage"
	"zombiezen.com/go/sqlite/sqlitex"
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

// A retained account/region row cannot establish ownership of a file.
func TestScopedProfileAmbiguousFile(t *testing.T) {
	for _, scenario := range []string{"first-import", "native-delete", "orphan"} {
		t.Run(scenario, func(t *testing.T) {
			e := newMigrationEnv(t, afero.NewMemMapFs())
			id := armotypes.ProfileIdentifier{
				ProfileScope: armotypes.ProfileScope{
					HostType: armotypes.HostTypeEcsEc2, Cluster: "demo-cluster",
					CloudAccountIdentifier: "demo-account", Region: "demo-region",
				},
				Name: "legacy-profile",
			}
			key := BuildContainerProfileKey(id, ContainerProfileKind)
			p := e.plain(id.Name)
			p.Annotations = map[string]string{
				profilelabels.ClusterMetadataKey:                id.Cluster,
				profilelabels.CloudAccountIdentifierMetadataKey: id.CloudAccountIdentifier,
				profilelabels.RegionMetadataKey:                 id.Region,
			}
			require.NoError(t, e.legacy.Create(e.ctx, key, p, nil, 0))
			path := makePayloadPath(filepath.Join(DefaultStorageRoot, key))
			original, err := afero.ReadFile(e.fs, path)
			require.NoError(t, err)
			legacyKey := K8sKeysToPath("", softwarecomposition.GroupName, ContainerProfileKind, "", id.CloudAccountIdentifier, id.Region)
			raw, err := ReadMetadata(e.fixture, key)
			require.NoError(t, err)
			var row PartialObjectMetadata
			require.NoError(t, json.Unmarshal(raw, &row))
			row.UID = "conflicting-uid"
			if scenario == "native-delete" {
				row.Name = "sibling"
			}
			raw, err = json.Marshal(row)
			require.NoError(t, err)
			if scenario != "orphan" {
				require.NoError(t, WriteJSON(e.fixture, legacyKey, raw))
			}
			if scenario != "native-delete" {
				require.NoError(t, DeleteMetadata(e.fixture, key, nil))
			}
			e.startNew()
			require.NoError(t, ReconcileScopedContainerProfileKeys(e.ctx, e.pool, e.gate, e.fs, DefaultStorageRoot, e.scheme, id.HostType, false))
			opts := ContainerProfileMigrationOptions{ScopedHostType: id.HostType}
			require.True(t, e.mustMigrate(opts).SweepsRun)
			if scenario == "orphan" {
				require.Equal(t, id.Name, e.mustStoreGet(key).Name)
				return
			}
			if scenario == "native-delete" {
				require.NoError(t, e.store.Delete(e.ctx, key, &softwarecomposition.ContainerProfile{}, nil, nil, nil, storage.DeleteOptions{}))
			}
			_, err = e.storeGet(key)
			require.True(t, storage.IsNotFound(err), "unexpected exact read: %v", err)
			_, err = ReadMetadata(e.fixture, legacyKey)
			require.NoError(t, err)
			e.stopNew()

			require.Equal(t, 1, e.export(ContainerProfileExportOptions{DryRun: true}).AmbiguousFiles)
			got, err := afero.ReadFile(e.fs, path)
			require.NoError(t, err)
			require.Equal(t, original, got)
			report := e.export(ContainerProfileExportOptions{})
			require.Zero(t, report.StaleFilesRemoved)
			require.Equal(t, 1, report.AmbiguousFiles)
			_, err = e.storeGetLegacy(key)
			require.True(t, storage.IsNotFound(err), "ambiguous payload still served: %v", err)
			saved, err := afero.ReadFile(e.fs, makeTempPayloadPath(path, ".ambiguous"))
			require.NoError(t, err)
			require.Equal(t, original, saved)

			// A later export must never overwrite the only recovery copy.
			require.NoError(t, afero.WriteFile(e.fs, path, original, 0600))
			_, err = ExportContainerProfiles(e.ctx, e.pool, e.fs, DefaultStorageRoot, e.scheme, ContainerProfileExportOptions{})
			require.ErrorContains(t, err, "refusing to overwrite")
			_, err = e.fs.Stat(path)
			require.NoError(t, err)
		})
	}
}

func TestScopedProfileFirstSweepAfterLegacyMove(t *testing.T) {
	e := newMigrationEnv(t, afero.NewMemMapFs())
	id := armotypes.ProfileIdentifier{
		ProfileScope: armotypes.ProfileScope{HostType: armotypes.HostTypeEcsEc2, Cluster: "demo-cluster",
			CloudAccountIdentifier: "demo-account", Region: "demo-region"},
		Name: "older",
	}
	profile := func(name string) *softwarecomposition.ContainerProfile {
		p := e.plain(name)
		p.Annotations = map[string]string{
			profilelabels.ClusterMetadataKey:                id.Cluster,
			profilelabels.CloudAccountIdentifierMetadataKey: id.CloudAccountIdentifier,
			profilelabels.RegionMetadataKey:                 id.Region,
		}
		return p
	}
	old := BuildContainerProfileKey(id, ContainerProfileKind)
	require.NoError(t, e.legacy.Create(e.ctx, old, profile(id.Name), nil, 0))
	require.NoError(t, DeleteMetadata(e.fixture, old, nil))

	e.startNew()
	id.Name = "current"
	key := BuildContainerProfileKey(id, ContainerProfileKind)
	require.NoError(t, e.store.Create(e.ctx, key, profile(id.Name), nil, 0))
	kind, scope, name := objectRowKey(key)
	for _, table := range []string{"metadata", "payloads"} {
		require.NoError(t, sqlitex.Execute(e.fixture, "UPDATE "+table+" SET namespace=?, name=? WHERE kind=? AND namespace=? AND name=?", &sqlitex.ExecOptions{
			Args: []any{id.CloudAccountIdentifier, id.Region, kind, scope, name},
		}))
	}
	require.False(t, e.migrationDone())
	// Simulate a restart after committing the move but before the first sweep.
	for range 2 {
		require.NoError(t, ReconcileScopedContainerProfileKeys(e.ctx, e.pool, e.gate, e.fs, DefaultStorageRoot, e.scheme, id.HostType, false))
	}
	require.True(t, e.mustMigrate(ContainerProfileMigrationOptions{ScopedHostType: id.HostType}).SweepsRun)
	require.Equal(t, name, e.mustStoreGet(key).Name)
	_, err := e.storeGet(old)
	require.True(t, storage.IsNotFound(err), "unverified sibling imported: %v", err)
	e.stopNew()
	require.Equal(t, 1, e.export(ContainerProfileExportOptions{DryRun: true}).AmbiguousFiles)
}
