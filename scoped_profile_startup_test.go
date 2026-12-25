package main

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/armosec/armoapi-go/armotypes"
	profilelabels "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/install"
	"github.com/kubescape/storage/pkg/config"
	"github.com/kubescape/storage/pkg/registry/file"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/storage"
	"zombiezen.com/go/sqlite/sqlitex"
)

// Use the real storage writer and startup path. SQL relocates only the primary
// keys to the pre-fix layout in a fixed build; an old build already writes
// that layout. Both revisions then see identical inputs on disk.
func TestScopedContainerProfileStartupUpgrade(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, hostType := range []armotypes.HostType{armotypes.HostTypeEcsEc2, armotypes.HostTypeEc2} {
			t.Run(fmt.Sprintf("native=%t/%s", native, hostType), func(t *testing.T) {
				ctx := t.Context()
				root := "/fixture"
				fs := afero.NewMemMapFs()
				db := filepath.Join(t.TempDir(), "metadata.sq3")
				pool := file.NewPoolWithOptions(db, file.PoolOptions{DisableAutoCheckpoint: native})
				t.Cleanup(func() { require.NoError(t, pool.Close()) })
				scheme := runtime.NewScheme()
				install.Install(scheme)
				var gate *file.WriteGate
				var err error
				if native {
					gate, err = file.NewWriteGate(ctx, pool)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, gate.Close()) })
				}
				newStore := func() (storage.Interface, func()) {
					if native {
						store, err := file.NewObjectStore(pool, db, nil, scheme, nil, nil, gate, file.ObjectStoreOptions{CheckpointInterval: time.Hour})
						require.NoError(t, err)
						return store, func() { require.NoError(t, store.Close()) }
					}
					return file.NewStorageImpl(fs, root, pool, nil, scheme), func() {}
				}

				const account, region, scope, name = "123456789012", "test-region", "test-scope", "web"
				id := armotypes.ProfileIdentifier{ProfileScope: armotypes.ProfileScope{
					HostType: hostType, Cluster: scope, HostID: scope, CloudAccountIdentifier: account, Region: region,
				}, Name: name}
				key := file.BuildContainerProfileKey(id, file.ContainerProfileKind)
				store, stop := newStore()
				input := &softwarecomposition.ContainerProfile{ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: "fixture", UID: types.UID("fixture-original"),
					Annotations: map[string]string{
						profilelabels.ClusterMetadataKey: scope, profilelabels.HostIDMetadataKey: scope,
						profilelabels.CloudAccountIdentifierMetadataKey: account, profilelabels.RegionMetadataKey: region,
					},
				}, Spec: softwarecomposition.ContainerProfileSpec{ImageTag: "fixture:v1"}}
				require.NoError(t, store.Create(ctx, key, input, nil, 0))
				ambiguous := id
				ambiguous.CloudAccountIdentifier = "234567890123"
				ambiguousKey := file.BuildContainerProfileKey(ambiguous, file.ContainerProfileKind)
				other := input.DeepCopy()
				other.ResourceVersion = ""
				other.UID = types.UID("fixture-other")
				other.Annotations[profilelabels.CloudAccountIdentifierMetadataKey] = ambiguous.CloudAccountIdentifier
				require.NoError(t, store.Create(ctx, ambiguousKey, other, nil, 0))
				stop()

				seedLegacyKeys := func() {
					conn, err := pool.Take(ctx)
					require.NoError(t, err)
					defer pool.Put(conn)
					for _, legacyAccount := range []string{account, ambiguous.CloudAccountIdentifier} {
						for _, table := range []string{"metadata", "payloads"} {
							require.NoError(t, sqlitex.Execute(conn, "UPDATE "+table+" SET namespace=?, name=? WHERE kind=? AND namespace=? AND name=?", &sqlitex.ExecOptions{
								Args: []any{legacyAccount, region, file.ContainerProfileKind, scope + "/" + legacyAccount + "/" + region, name},
							}))
						}
					}
					// Model an old shared row that does not belong to the
					// surviving payload. It must not be moved or deleted.
					require.NoError(t, sqlitex.Execute(conn, "UPDATE metadata SET metadata=json_set(metadata, '$.uid', 'fixture-conflicting') WHERE kind=? AND namespace=? AND name=?", &sqlitex.ExecOptions{
						Args: []any{file.ContainerProfileKind, ambiguous.CloudAccountIdentifier, region},
					}))
					require.NoError(t, sqlitex.Execute(conn, "INSERT INTO migration_state(name,state,counts) VALUES('containerprofile','done','{}')", nil))
				}
				seedLegacyKeys()
				cfg := config.Config{HostType: hostType, ContainerProfileSqliteBackend: native, PoolTimeout: time.Second}
				// A mismatched sibling does not share the corrected identity.
				sibling := id
				sibling.Name = "other"
				for range 2 {
					require.NoError(t, migratePersistentStorage(ctx, pool, gate, fs, root, cfg))
					func() {
						reader, closeReader := newStore()
						defer closeReader()
						var metadata, full softwarecomposition.ContainerProfile
						require.NoError(t, reader.Get(ctx, key, storage.GetOptions{ResourceVersion: softwarecomposition.ResourceVersionMetadata}, &metadata), "profile metadata readable after upgrade")
						require.NoError(t, reader.Get(ctx, key, storage.GetOptions{ResourceVersion: softwarecomposition.ResourceVersionFullSpec}, &full))
						require.Equal(t, name, metadata.Name)
						require.Equal(t, input.UID, metadata.UID)
						require.Equal(t, metadata.ResourceVersion, full.ResourceVersion)
						require.Equal(t, "fixture:v1", full.Spec.ImageTag)
						err := reader.Get(ctx, file.BuildContainerProfileKey(sibling, file.ContainerProfileKind), storage.GetOptions{ResourceVersion: softwarecomposition.ResourceVersionMetadata}, &metadata)
						require.True(t, storage.IsNotFound(err), "sibling must not inherit old account/region metadata: %v", err)
						err = reader.Get(ctx, ambiguousKey, storage.GetOptions{ResourceVersion: softwarecomposition.ResourceVersionMetadata}, &metadata)
						require.True(t, storage.IsNotFound(err), "conflicting metadata must not be assigned: %v", err)
						conn, err := pool.Take(ctx)
						require.NoError(t, err)
						defer pool.Put(conn)
						raw, err := file.ReadMetadata(conn, file.K8sKeysToPath("", softwarecomposition.GroupName, file.ContainerProfileKind, "", ambiguous.CloudAccountIdentifier, region))
						require.NoError(t, err, "unresolved old row must remain recoverable")
						require.Contains(t, string(raw), "fixture-conflicting")
					}()
				}
			})
		}
	}
}
