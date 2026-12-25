package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/armosec/armoapi-go/armotypes"
	"github.com/kubescape/go-logger"
	"github.com/kubescape/go-logger/helpers"
	profilelabels "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/spf13/afero"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitemigration"
	"zombiezen.com/go/sqlite/sqlitex"
)

// ReconcileScopedContainerProfileKeys runs at startup before readers or
// writers are created. It repairs pre-fix account/region keys in either
// backend, independently of the filesystem import's completion marker.
// The configured host type tells us which annotations form the scope; only
// agreeing metadata and a surviving payload can establish the full identity.
func ReconcileScopedContainerProfileKeys(ctx context.Context, pool *sqlitemigration.Pool, gate *WriteGate, fs afero.Fs, root string, scheme *runtime.Scheme, hostType armotypes.HostType, dryRun bool) error {
	if hostType == "" || hostType == armotypes.HostTypeKubernetes {
		return nil
	}

	const batchSize = 128
	for cursor := int64(0); ; {
		type candidate struct {
			rowid           int64
			account, region string
			meta            metav1.ObjectMeta
			native          bool
		}
		var candidates []candidate
		next := cursor
		conn, err := pool.Take(ctx)
		if err != nil {
			return err
		}
		err = sqlitex.Execute(conn, `SELECT rowid, namespace, name, metadata, rv IS NOT NULL
			FROM metadata WHERE kind = ? AND rowid > ?
			ORDER BY rowid LIMIT ?`, &sqlitex.ExecOptions{
			Args: []any{ContainerProfileKind, cursor, batchSize},
			ResultFunc: func(s *sqlite.Stmt) error {
				next = s.ColumnInt64(0)
				c := candidate{rowid: next, account: s.ColumnText(1), region: s.ColumnText(2), native: s.ColumnInt64(4) != 0}
				var row PartialObjectMetadata
				if err := json.Unmarshal([]byte(s.ColumnText(3)), &row); err != nil {
					return nil
				}
				if scopedUpgradeKey(hostType, c.account, c.region, &row.ObjectMeta) != "" {
					c.meta = row.ObjectMeta
					candidates = append(candidates, c)
				}
				return nil
			},
		})
		pool.Put(conn)
		if err != nil {
			return fmt.Errorf("read scoped containerprofile candidates: %w", err)
		}
		if next == cursor {
			return nil
		}
		cursor = next
		for _, c := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := scopedUpgradeKey(hostType, c.account, c.region, &c.meta)
			payload, err := scopedUpgradePayload(ctx, pool, fs, root, scheme, key, c.account, c.region, c.native)
			if err != nil {
				return err
			}
			if payload == nil || scopedUpgradeKey(hostType, c.account, c.region, &payload.ObjectMeta) != key ||
				c.meta.UID != payload.UID || c.meta.ResourceVersion != payload.ResourceVersion {
				logger.L().Warning("scoped containerprofile migration: ambiguous legacy row retained", helpers.Interface("rowID", c.rowid))
				continue
			}
			if dryRun {
				continue
			}
			dstKind, dstScope, dstName := objectRowKey(key)
			err = prefixTransaction(ctx, pool, gate, func(conn *sqlite.Conn) error {
				// An already exact row (or a detached exact payload) must
				// never be replaced by data recovered from a legacy key.
				if err := sqlitex.Execute(conn, `UPDATE metadata SET namespace = ?, name = ?
					WHERE rowid = ? AND kind = ? AND namespace = ? AND name = ?
					AND NOT EXISTS(SELECT 1 FROM metadata WHERE kind = ? AND namespace = ? AND name = ?)
					AND NOT EXISTS(SELECT 1 FROM payloads WHERE kind = ? AND namespace = ? AND name = ?)`, &sqlitex.ExecOptions{
					Args: []any{dstScope, dstName, c.rowid, dstKind, c.account, c.region, dstKind, dstScope, dstName, dstKind, dstScope, dstName},
				}); err != nil {
					return err
				}
				if conn.Changes() == 0 {
					return nil
				}
				// Once the shared row moves, a sibling file looks like an orphan.
				// Record its old scope in the same transaction so a restart before
				// the first sweep cannot lose that evidence. Export needs it too.
				if err := sqlitex.Execute(conn, `INSERT OR IGNORE INTO migration_state (name, state) VALUES (?, 'moved')`,
					&sqlitex.ExecOptions{Args: []any{movedScopeMarker(c.account, c.region)}}); err != nil {
					return err
				}
				if !c.native {
					return nil
				}
				if err := sqlitex.Execute(conn, `UPDATE payloads SET namespace = ?, name = ?
					WHERE kind = ? AND namespace = ? AND name = ?`, &sqlitex.ExecOptions{
					Args: []any{dstScope, dstName, dstKind, c.account, c.region},
				}); err != nil {
					return err
				}
				if conn.Changes() != 1 {
					return errors.New("proved scoped containerprofile payload disappeared during startup")
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("reconcile scoped containerprofile key: %w", err)
			}
		}
	}
}

func scopedUpgradeKey(hostType armotypes.HostType, account, region string, meta *metav1.ObjectMeta) string {
	if hostType == "" || hostType == armotypes.HostTypeKubernetes ||
		meta.Annotations[profilelabels.CloudAccountIdentifierMetadataKey] != account ||
		meta.Annotations[profilelabels.RegionMetadataKey] != region ||
		(meta.Namespace == account && meta.Name == region) {
		return ""
	}
	id := armotypes.ProfileIdentifier{ProfileScope: armotypes.ProfileScope{
		HostType: hostType, Cluster: meta.Annotations[profilelabels.ClusterMetadataKey],
		HostID: meta.Annotations[profilelabels.HostIDMetadataKey], CloudAccountIdentifier: account, Region: region,
	}, Name: meta.Name}
	if ValidateProfileIdentifier(id) != nil {
		return ""
	}
	return BuildContainerProfileKey(id, ContainerProfileKind)
}

func scopedUpgradePayload(ctx context.Context, pool *sqlitemigration.Pool, fs afero.Fs, root string, scheme *runtime.Scheme, key, account, region string, native bool) (*softwarecomposition.ContainerProfile, error) {
	if !native {
		payload, found, err := decodeLegacyFileAt(ctx, fs, root, key)
		if errors.Is(err, errLegacyFileAccess) {
			return nil, fmt.Errorf("read scoped legacy profile: %w", err)
		}
		if !found || err != nil {
			return nil, nil
		}
		return payload, nil
	}
	conn, err := pool.Take(ctx)
	if err != nil {
		return nil, err
	}
	var encoding string
	var body []byte
	err = sqlitex.Execute(conn, `SELECT encoding, body FROM payloads WHERE kind = ? AND namespace = ? AND name = ?`, &sqlitex.ExecOptions{
		Args: []any{ContainerProfileKind, account, region},
		ResultFunc: func(s *sqlite.Stmt) error {
			encoding = s.ColumnText(0)
			body = make([]byte, s.ColumnLen(1))
			s.ColumnBytes(1, body)
			return nil
		},
	})
	pool.Put(conn)
	if err != nil {
		return nil, fmt.Errorf("read scoped native profile: %w", err)
	}
	var profile softwarecomposition.ContainerProfile
	if len(body) == 0 || decodePayloadBody(scheme, encoding, body, &profile) != nil {
		return nil, nil
	}
	return &profile, nil
}

func movedScopeMarker(account, region string) string {
	return "containerprofile/moved/" + account + "/" + region
}

// hasLegacyScopedMetadata checks the pre-upgrade address after an exact
// lookup misses. A shared or moved row prevents treating a file as an orphan but
// cannot prove that the file belongs to a live profile.
func hasLegacyScopedMetadata(conn *sqlite.Conn, key string) (bool, error) {
	_, scope, _ := objectRowKey(key)
	if !strings.Contains(scope, "/") {
		return false, nil
	}
	prefix, group, kind, _, account, region := K8sPathToKeys(key)
	legacyKey := K8sKeysToPath(prefix, group, kind, "", account, region)
	_, err := ReadMetadata(conn, legacyKey)
	if errors.Is(err, ErrMetadataNotFound) {
		var moved bool
		err := sqlitex.Execute(conn, `SELECT 1 FROM migration_state WHERE name = ?`, &sqlitex.ExecOptions{
			Args:       []any{movedScopeMarker(account, region)},
			ResultFunc: func(*sqlite.Stmt) error { moved = true; return nil },
		})
		return moved, err
	}
	if err != nil {
		return false, fmt.Errorf("read legacy metadata %s: %w", legacyKey, err)
	}
	return true, nil
}
