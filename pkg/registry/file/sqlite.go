package file

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/armosec/armoapi-go/armotypes"
	"github.com/kubescape/go-logger"
	"github.com/kubescape/go-logger/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/utils"
	"k8s.io/apimachinery/pkg/runtime"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitemigration"
	"zombiezen.com/go/sqlite/sqlitex"
)

var (
	ErrMetadataNotFound = errors.New("metadata not found")
)

// DefaultPoolSize is the SQLite connection pool capacity used when NewPool is
// called with a non-positive size. It is made explicit (rather than relying on
// sqlitex's implicit default) so the consolidator's worker bound can be derived
// from a single knowable constant. It is also the default value of the
// config.Config.SqlitePoolSize knob when unset.
const DefaultPoolSize = 10

// DefaultBusyTimeout is the SQLite busy-timeout applied to every pooled
// connection when NewPool is called with a non-positive busyTimeout. It is
// also the default value of the config.Config.SqliteBusyTimeout knob when
// unset.
const DefaultBusyTimeout = 60 * time.Second

// SchemaMigrations returns the ordered SQLite migrations sqlitemigration
// applies to the metadata database. Migrations 3 and 4 are additive: the
// nullable rv/uid columns and the payloads table are written only by the
// ContainerProfile SQLite-native backend (ObjectStore); the legacy
// StorageImpl keeps writing (kind, namespace, name, metadata) and leaves them
// NULL / empty for every other kind. Migration 5 is the data migration's
// done-flag table (MigrateContainerProfiles). Migration 6 (is_time_series) is
// also additive with a constant DEFAULT, so SQLite backfills every existing
// row's logical value to 0 without a table rewrite: a base object row reads
// correctly as 0 immediately, and a TS row already in the database from
// before the upgrade reads as 0 too (wrongly "not a TS row") until it is next
// consolidated away -- the same bounded, self-healing staleness the rv/uid
// columns above already accept for pre-upgrade data, not a new kind of risk.
func SchemaMigrations() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS metadata (
			kind TEXT,
			namespace TEXT,
			name TEXT,
			metadata JSON,
			PRIMARY KEY (kind, namespace, name)
		);`,
		`CREATE TABLE IF NOT EXISTS time_series (
			kind TEXT,
			namespace TEXT,
			name TEXT,
			seriesID TEXT,
			reportTimestamp TEXT,
			status TEXT,
			tsSuffix TEXT,
			completion TEXT,
			previousReportTimestamp TEXT,
			hasData INTEGER DEFAULT 0,
			PRIMARY KEY (kind, namespace, name, seriesID, tsSuffix)
		);`,
		`ALTER TABLE metadata ADD COLUMN rv INTEGER;`,
		`ALTER TABLE metadata ADD COLUMN uid TEXT;`,
		`CREATE TABLE IF NOT EXISTS payloads (
			kind TEXT NOT NULL,
			namespace TEXT NOT NULL,
			name TEXT NOT NULL,
			encoding TEXT NOT NULL,
			body BLOB NOT NULL,
			PRIMARY KEY (kind, namespace, name)
		);`,
		`CREATE TABLE IF NOT EXISTS migration_state (
			name TEXT PRIMARY KEY,
			state TEXT NOT NULL,
			counts TEXT,
			updated_at TEXT
		);`,
		`ALTER TABLE metadata ADD COLUMN is_time_series INTEGER NOT NULL DEFAULT 0;`,
	}
}

// PoolOptions configures NewPoolWithOptions.
type PoolOptions struct {
	// Size is the pool capacity; non-positive falls back to DefaultPoolSize.
	Size int
	// BusyTimeout is the per-connection busy-timeout; non-positive falls back
	// to DefaultBusyTimeout.
	BusyTimeout time.Duration
	// DisableAutoCheckpoint sets PRAGMA wal_autocheckpoint=0 on EVERY pool
	// connection. Autocheckpoint is a per-connection sqlite3_wal_hook, so
	// setting it on one connection leaves the others checkpointing inside
	// their own COMMIT; the ObjectStore's background PASSIVE checkpointer
	// takes over that job. Off by default so flag-off is byte-identical.
	DisableAutoCheckpoint bool
	// PrepareConn, when set, runs on every connection after the standard
	// preparation.
	PrepareConn func(conn *sqlite.Conn) error
	// Authorizer, when set, returns a per-connection authorizer consulted
	// after the package's own write-statement authorizer (tests install
	// statement recorders through it). SetAuthorizer replaces rather than
	// chains, so this is the one way to add a second authorizer.
	Authorizer func(conn *sqlite.Conn) sqlite.Authorizer
	// OnOpenError, when set, replaces the default reporting of the errors the
	// pool hits while it initializes the database (tests capture them through
	// it): a failed attempt to open the file, which the pool retries, a failed
	// connection preparation or schema migration, which ends the pool's
	// initialization and is also returned by Take, and a failed close after
	// either of those. The default logs them at Error level, throttled.
	OnOpenError func(err error)
}

// openErrorLogInterval bounds how often a failing database open is logged.
// The pool retries the open on every Take, so an unthrottled log would grow
// at request rate.
const openErrorLogInterval = 30 * time.Second

// openErrorThrottle lets the first error through and then one per interval,
// counting the ones in between.
type openErrorThrottle struct {
	mu         sync.Mutex
	interval   time.Duration
	now        func() time.Time
	last       time.Time
	reported   bool
	suppressed int
}

func newOpenErrorThrottle(interval time.Duration, now func() time.Time) *openErrorThrottle {
	return &openErrorThrottle{interval: interval, now: now}
}

// allow reports whether the caller should log now, and how many errors were
// suppressed since the last one that was logged.
func (t *openErrorThrottle) allow() (suppressed int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if t.reported && now.Sub(t.last) < t.interval {
		t.suppressed++
		return 0, false
	}
	suppressed = t.suppressed
	t.suppressed = 0
	t.last = now
	t.reported = true
	return suppressed, true
}

// logOpenError is the default PoolOptions.OnOpenError. Without it a database
// that cannot be opened is silent: the pool keeps retrying, never becomes
// ready, and every Take only reports that its context ended. The pool also
// reports here a failed connection preparation or schema migration and a
// failed close after one, so the message names initialization rather than
// the open; the error itself says which step failed.
func logOpenError(path string) func(err error) {
	throttle := newOpenErrorThrottle(openErrorLogInterval, time.Now)
	return func(err error) {
		suppressed, ok := throttle.allow()
		if !ok {
			return
		}
		logger.L().Error("sqlite pool - error while initializing the database",
			helpers.Error(err),
			helpers.String("path", path),
			helpers.Int("suppressedSinceLastLog", suppressed))
	}
}

// poolRef hands the pool pointer to authorizers created before NewPool
// returns (the migration connection is prepared inside NewPool).
type poolRef struct {
	pool atomic.Pointer[sqlitemigration.Pool]
}

// writeAuthorizer is installed on every pool connection. It reports each
// INSERT/UPDATE/DELETE prepared on the connection to noteWriteStatement —
// the instrument behind the write-gate invariant (AC-G1 of
// .omc/plans/write-gate-sharing.md): with a write gate on the pool, a write
// statement on any connection the gate does not own is an ungated writer
// that busy-waits against the gate for the whole busy timeout. Prepare-time
// is sufficient: a statement re-executed through the connection's statement
// cache was first prepared, and recorded, on that same connection.
type writeAuthorizer struct {
	ref  *poolRef
	conn *sqlite.Conn
	next sqlite.Authorizer
}

func (a *writeAuthorizer) Authorize(action sqlite.Action) sqlite.AuthResult {
	switch action.Type() {
	case sqlite.OpInsert, sqlite.OpUpdate, sqlite.OpDelete:
		if pool := a.ref.pool.Load(); pool != nil {
			noteWriteStatement(pool, a.conn, action.Type(), action.Table())
		}
	}
	if a.next != nil {
		return a.next.Authorize(action)
	}
	return sqlite.AuthResultOK
}

// NewPool creates a new SQLite connection pool at the given path.
// It returns an error if the connection cannot be opened or the database cannot be initialized.
// It is your responsibility to call conn.Close() when you no longer need conn.
//
// size and busyTimeout are the pool capacity and per-connection busy-timeout;
// a non-positive value for either falls back to DefaultPoolSize /
// DefaultBusyTimeout respectively. Both are operator-tunable via
// config.Config (SqlitePoolSize / SqliteBusyTimeout) — see pkg/config.
func NewPool(path string, size int, busyTimeout time.Duration) *sqlitemigration.Pool {
	return NewPoolWithOptions(path, PoolOptions{Size: size, BusyTimeout: busyTimeout})
}

// NewPoolWithOptions is NewPool with the full option set.
func NewPoolWithOptions(path string, opts PoolOptions) *sqlitemigration.Pool {
	size := opts.Size
	if size < 1 {
		size = DefaultPoolSize
	}
	busyTimeout := opts.BusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = DefaultBusyTimeout
	}
	onOpenError := opts.OnOpenError
	if onOpenError == nil {
		onOpenError = logOpenError(path)
	}
	ref := &poolRef{}
	pool := sqlitemigration.NewPool(path,
		sqlitemigration.Schema{Migrations: SchemaMigrations()},
		sqlitemigration.Options{
			PoolSize: size,
			OnError:  onOpenError,
			// Under write bursts (per-container profile churn plus the
			// RogueArtifact class) a writer can hold the lock beyond the
			// driver's 10s default busy timeout on slow disks, surfacing raw
			// "database is locked" to API clients. Wait instead of failing.
			PrepareConn: func(conn *sqlite.Conn) error {
				conn.SetBusyTimeout(busyTimeout)
				if opts.DisableAutoCheckpoint {
					if err := sqlitex.ExecuteTransient(conn, `PRAGMA wal_autocheckpoint=0`, nil); err != nil {
						return fmt.Errorf("disable wal_autocheckpoint: %w", err)
					}
				}
				var next sqlite.Authorizer
				if opts.Authorizer != nil {
					next = opts.Authorizer(conn)
				}
				if err := conn.SetAuthorizer(&writeAuthorizer{ref: ref, conn: conn, next: next}); err != nil {
					return fmt.Errorf("install write authorizer: %w", err)
				}
				if opts.PrepareConn != nil {
					return opts.PrepareConn(conn)
				}
				return nil
			},
		})
	ref.pool.Store(pool)
	return pool
}

// NewTestPool creates a new temporary SQLite connection (for testing only).
func NewTestPool(dir string) *sqlitemigration.Pool {
	path := filepath.Join(dir, "test.sq3")
	_ = os.Remove(path)
	return NewPool(path, 0, 0)
}

func K8sKeysToPath(prefix, root, kind, cluster, namespace, name string) string {
	if cluster == "" {
		return fmt.Sprintf("%s/%s/%s/%s/%s", prefix, root, kind, namespace, name)
	}
	return fmt.Sprintf("%s/%s/%s/%s/%s/%s", prefix, root, kind, cluster, namespace, name)
}

const sbomSyftKeyPrefix = "/" + softwarecomposition.GroupName + "/sbomsyfts/"

func sbomSyftKey(namespace, name string) string {
	return sbomSyftKeyPrefix + namespace + "/" + name
}

// K8sClusterScopedKeysToPath builds the storage key for a cluster-scoped
// resource. Unlike K8sKeysToPath it emits no namespace segment, matching the
// genericregistry NoNamespaceKeyFunc (<prefix>/<root>/<kind>/<name>) the REST
// endpoint writes cluster-scoped resources under. Calling K8sKeysToPath with
// an empty namespace would instead yield a stray empty segment
// (<prefix>/<root>/<kind>//<name>) that does not match the stored key.
func K8sClusterScopedKeysToPath(prefix, root, kind, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s", prefix, root, kind, name)
}

func ECSKeysToPath(prefix, root, kind, cluster, cloudAccountIdentifier, region, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s", prefix, root, kind, cluster, cloudAccountIdentifier, region, name)
}

func HostKeysToPath(prefix, root, kind, hostID, cloudAccountIdentifier, region, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s", prefix, root, kind, hostID, cloudAccountIdentifier, region, name)
}

// K8sPathToKeys splits a storage key into prefix, root, kind, cluster,
// namespace and name. It receives already-joined keys of several shapes and
// cannot tell them apart, so the "namespace" it returns is only a namespace for
// namespaced Kubernetes keys:
//
//	<prefix>/<root>/<kind>/<namespace>/<name>            namespace, name
//	<prefix>/<root>/<kind>/<cluster>/<namespace>/<name>  cluster, namespace, name
//	<prefix>/<root>/<kind>/<namespace>                   namespace (list in a namespace)
//	<prefix>/<root>/<kind>                               all empty (list across namespaces)
//	<prefix>/<root>/<kind>/<name>                        the cluster-scoped object's name, as namespace
//
// It deliberately does not validate the namespace (#583). A cluster-scoped name
// (K8sClusterScopedKeysToPath) lands in the namespace slot and may contain dots,
// which a namespace may not, so a namespace check here would reject valid keys.
// It also has no way to report an error to its callers, and the payload file
// path is built from the raw key (filepath.Join(s.root, key)), not from what this
// returns. Segments are validated where they are still separate values instead:
// the REST store validates the namespace before building a key (#539) and
// ValidateProfileIdentifier checks container profile keys.
func K8sPathToKeys(path string) (string, string, string, string, string, string) {
	return k8sPathParts(strings.Split(path, "/"))
}

// objectRowKey returns the SQLite identity of an exact object key. A scoped
// ContainerProfile uses the three validated scope segments as its namespace
// column: the separators preserve segment boundaries and cannot occur in a
// Kubernetes namespace. List/export can rebuild the original path by joining
// the namespace column and name, without changing the database schema.
func objectRowKey(path string) (kind, namespace, name string) {
	parts := strings.Split(path, "/")
	if len(parts) == 7 && parts[1] == softwarecomposition.GroupName && IsContainerProfileKind(parts[2]) &&
		parts[3] != "" && parts[4] != "" && parts[5] != "" && parts[6] != "" {
		return parts[2], strings.Join(parts[3:6], "/"), parts[6]
	}
	_, _, kind, _, namespace, name = k8sPathParts(parts)
	return
}

func k8sPathParts(s []string) (string, string, string, string, string, string) {
	if len(s) >= 6 {
		return s[0], s[1], s[2], s[3], s[4], s[5]
	}
	// ensure we have at least 6 parts by padding with empty strings
	for len(s) < 6 {
		s = append(s, "")
	}
	// handle legacy format (4 or 5 parts) where the cluster segment is missing
	// in these cases, we shift namespace/name to their correct return indices
	return s[0], s[1], s[2], "", s[3], s[4]
}

// BuildContainerProfileKey constructs a storage key from a ProfileIdentifier.
// The key format is determined by id.HostType (defaults to K8s when empty).
// For K8s and ECS the cluster is embedded in the key so that ParseContainerProfileKey
// can reconstruct a fully self-contained ProfileIdentifier without external context.
func BuildContainerProfileKey(id armotypes.ProfileIdentifier, kind string) string {
	switch id.HostType {
	case armotypes.HostTypeEcsEc2, armotypes.HostTypeEcsFargate:
		return ECSKeysToPath("", softwarecomposition.GroupName, kind, id.Cluster, id.CloudAccountIdentifier, id.Region, id.Name)
	// If host type is not set, use K8s format (backward compatibility)
	case armotypes.HostTypeKubernetes, "":
		return K8sKeysToPath("", softwarecomposition.GroupName, kind, id.Cluster, id.Namespace, id.Name)
	default:
		return HostKeysToPath("", softwarecomposition.GroupName, kind, id.HostID, id.CloudAccountIdentifier, id.Region, id.Name)
	}
}

// ValidateProfileIdentifier refuses an identifier whose segments would not survive the
// round trip through BuildContainerProfileKey and ParseContainerProfileKey: a segment
// with a slash, "." or ".." changes the key's shape or walks out of it for every host
// type, and an ECS or Host key has no shape for an empty segment, while a Kubernetes key
// keeps its legacy form without a cluster.
func ValidateProfileIdentifier(id armotypes.ProfileIdentifier) error {
	var segments []string
	mayBeEmpty := false
	switch id.HostType {
	case armotypes.HostTypeEcsEc2, armotypes.HostTypeEcsFargate:
		segments = []string{id.Cluster, id.CloudAccountIdentifier, id.Region, id.Name}
	case armotypes.HostTypeKubernetes, "":
		segments = []string{id.Cluster, id.Namespace, id.Name}
		mayBeEmpty = true
	default:
		segments = []string{id.HostID, id.CloudAccountIdentifier, id.Region, id.Name}
	}
	for _, segment := range segments {
		if segment == "" {
			if mayBeEmpty {
				continue
			}
			return fmt.Errorf("profile identifier %+v: an empty segment has no place in a %q key", id, id.HostType)
		}
		if msg := utils.PathSegmentProblem(segment); msg != "" {
			return fmt.Errorf("profile identifier segment %q: %s", segment, msg)
		}
	}
	return nil
}

// ParseContainerProfileKey parses a storage key back into a ProfileIdentifier
// plus the prefix, root, and kind segments that are common to all key formats.
// hostType determines how segments are interpreted; empty defaults to K8s.
func ParseContainerProfileKey(key string, hostType armotypes.HostType) (id armotypes.ProfileIdentifier, prefix, root, kind string, err error) {
	parts := strings.Split(key, "/")

	id = armotypes.ProfileIdentifier{}
	id.HostType = hostType

	if len(parts) < 3 {
		return id, "", "", "", fmt.Errorf("invalid key format: expected at least 3 parts, got %d", len(parts))
	}
	prefix = parts[0]
	root = parts[1]
	kind = parts[2]

	switch hostType {
	case armotypes.HostTypeEcsEc2, armotypes.HostTypeEcsFargate:
		// format: prefix/root/kind/cluster/cloudAccountIdentifier/region/name
		if len(parts) < 7 {
			return id, prefix, root, kind, fmt.Errorf("invalid ECS key format: expected 7 parts, got %d", len(parts))
		}
		id.Cluster = parts[3]
		id.CloudAccountIdentifier = parts[4]
		id.Region = parts[5]
		id.Name = parts[6]
	case armotypes.HostTypeKubernetes, "":
		if len(parts) >= 6 {
			// new format with cluster: prefix/root/kind/cluster/namespace/name
			id.Cluster = parts[3]
			id.Namespace = parts[4]
			id.Name = parts[5]
		} else if len(parts) >= 5 {
			// legacy format without cluster: prefix/root/kind/namespace/name
			id.Namespace = parts[3]
			id.Name = parts[4]
		} else {
			return id, prefix, root, kind, fmt.Errorf("invalid K8s key format: expected at least 5 parts, got %d", len(parts))
		}
		if hostType == "" {
			id.HostType = armotypes.HostTypeKubernetes
		}
	default:
		if len(parts) < 7 {
			return id, prefix, root, kind, fmt.Errorf("invalid Host key format: expected 7 parts, got %d", len(parts))
		}
		id.HostID = parts[3]
		id.CloudAccountIdentifier = parts[4]
		id.Region = parts[5]
		id.Name = parts[6]
	}
	return id, prefix, root, kind, nil
}

func countMetadata(conn *sqlite.Conn, path string) (int64, error) {
	_, _, kind, _, namespace, _ := K8sPathToKeys(path)
	var count int64
	observeStmt("countMetadata")
	err := sqlitex.Execute(conn,
		`SELECT COUNT(*) FROM metadata
                WHERE kind = :kind
                  AND (:namespace = '' OR namespace = :namespace)`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				count = stmt.ColumnInt64(0)
				return nil
			},
		})
	if err != nil {
		return 0, fmt.Errorf("count metadata: %w", err)
	}
	return count, nil
}

// DeleteMetadata deletes metadata for the given path and unmarshals the deleted metadata into the provided runtime.Object.
func DeleteMetadata(conn *sqlite.Conn, path string, metadata runtime.Object) error {
	kind, namespace, name := objectRowKey(path)
	observeStmt("DeleteMetadata")
	err := sqlitex.Execute(conn,
		`DELETE FROM metadata
				WHERE kind = :kind
				  AND namespace = :namespace
				  AND name = :name
				RETURNING metadata`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":name": name},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				metadataJSON := stmt.ColumnText(0)
				if metadata == nil {
					return nil
				}
				return json.Unmarshal([]byte(metadataJSON), metadata)
			},
		})
	if err != nil {
		return fmt.Errorf("delete metadata: %w", err)
	}
	return nil
}

// DeletePayloads deletes the payloads row for the given path, if any.
func DeletePayloads(conn *sqlite.Conn, path string) error {
	kind, namespace, name := objectRowKey(path)
	observeStmt("DeletePayloads")
	err := sqlitex.Execute(conn,
		`DELETE FROM payloads
				WHERE kind = :kind
				  AND namespace = :namespace
				  AND name = :name`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":name": name},
		})
	if err != nil {
		return fmt.Errorf("delete payloads: %w", err)
	}
	return nil
}

// fallbackCandidate is one key's metadata row joined with its payloads row,
// carrying exactly what the rollback read fallback's predicate needs
// (.omc/plans/rollback-safety-guard.md, Part 2): the rv/uid stamping source,
// the is_time_series scoping column and the payloads body, read together in
// a single statement.
type fallbackCandidate struct {
	// rvNull is the row's `rv IS NULL` — predicate condition 2 fails when true.
	rvNull bool
	// rv is the metadata row's rv column; meaningful only when !rvNull.
	rv int64
	// uid is the metadata row's uid column; "" when the column is NULL.
	uid string
	// isTimeSeries is the row's is_time_series column — predicate condition 3
	// fails when true.
	isTimeSeries bool
	// payloadsFound reports whether a payloads row exists for the key —
	// predicate condition 4 fails when false.
	payloadsFound bool
	// encoding/body are the payloads row's columns; meaningful only when
	// payloadsFound.
	encoding string
	body     []byte
}

// readFallbackCandidate reads the metadata row for path together with its
// payloads row, in the same metadata-JOIN-payloads shape readExportRows uses
// (sqliteobject_export.go), but as a LEFT JOIN so that a metadata row with no
// payloads row is still reported (condition 4 must be observed, not inferred
// from an empty result set). nil, nil when no metadata row exists at all.
func readFallbackCandidate(conn *sqlite.Conn, path string) (*fallbackCandidate, error) {
	kind, namespace, name := objectRowKey(path)
	var out *fallbackCandidate
	observeStmt("readFallbackCandidate")
	err := sqlitex.Execute(conn,
		`SELECT m.rv IS NULL, m.rv, m.uid, m.is_time_series, p.rowid IS NOT NULL, p.encoding, p.body
				FROM metadata m LEFT JOIN payloads p
				  ON p.kind = m.kind AND p.namespace = m.namespace AND p.name = m.name
				WHERE m.kind = :kind
				  AND m.namespace = :namespace
				  AND m.name = :name`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":name": name},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				c := fallbackCandidate{
					rvNull:        stmt.ColumnInt64(0) == 1,
					rv:            stmt.ColumnInt64(1),
					uid:           stmt.ColumnText(2),
					isTimeSeries:  stmt.ColumnInt64(3) != 0,
					payloadsFound: stmt.ColumnInt64(4) == 1,
					encoding:      stmt.ColumnText(5),
				}
				c.body = make([]byte, stmt.ColumnLen(6))
				stmt.ColumnBytes(6, c.body)
				out = &c
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("read fallback candidate: %w", err)
	}
	return out, nil
}

// deleteMetadataRaw is DeleteMetadata returning the deleted row's JSON
// instead of decoding it: under the write gate the decode belongs after the
// hold (INV-1′), not inside the RETURNING callback. nil when no row matched.
func deleteMetadataRaw(conn *sqlite.Conn, path string) ([]byte, error) {
	kind, namespace, name := objectRowKey(path)
	var raw []byte
	observeStmt("DeleteMetadata")
	err := sqlitex.Execute(conn,
		`DELETE FROM metadata
				WHERE kind = :kind
				  AND namespace = :namespace
				  AND name = :name
				RETURNING metadata`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":name": name},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				raw = []byte(stmt.ColumnText(0))
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("delete metadata: %w", err)
	}
	return raw, nil
}

func listMetadataKeys(conn *sqlite.Conn, path, cont string, limit int64) ([]string, string, error) {
	prefix, root, kind, _, namespace, _ := K8sPathToKeys(path)
	if cont == "" {
		cont = "0"
	}
	var last string
	var names []string
	observeStmt("listMetadataKeys")
	err := sqlitex.Execute(conn,
		`SELECT rowid, namespace, name FROM metadata
                WHERE kind = :kind
                    AND (:namespace = '' OR namespace = :namespace)
                	AND rowid > :cont
					AND is_time_series = 0
				ORDER BY rowid
				LIMIT :limit`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":cont": cont, ":limit": limit},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				last = stmt.ColumnText(0)
				ns := stmt.ColumnText(1)
				name := stmt.ColumnText(2)
				names = append(names, K8sKeysToPath(prefix, root, kind, "", ns, name))
				return nil
			},
		})
	if err != nil {
		return nil, "", fmt.Errorf("list names: %w", err)
	}
	return names, last, nil
}

func listMetadata(conn *sqlite.Conn, path, cont string, limit int64) ([]string, string, error) {
	_, _, kind, _, namespace, _ := K8sPathToKeys(path)
	if cont == "" {
		cont = "0"
	}
	var last string
	var metadataJSONs []string
	observeStmt("listMetadata")
	err := sqlitex.Execute(conn,
		`SELECT rowid, metadata FROM metadata
                WHERE kind = :kind
                    AND (:namespace = '' OR namespace = :namespace)
                	AND rowid > :cont
					AND is_time_series = 0
				ORDER BY rowid
				LIMIT :limit`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":cont": cont, ":limit": limit},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				last = stmt.ColumnText(0)
				metadataJSON := stmt.ColumnText(1)
				metadataJSONs = append(metadataJSONs, metadataJSON)
				return nil
			},
		})
	if err != nil {
		return nil, "", fmt.Errorf("list metadata: %w", err)
	}
	return metadataJSONs, last, nil
}

// hasMetadataAfter reports whether the list at path has a row after the rowid
// cont, with the same filter as listMetadata and listMetadataKeys. GetList uses
// it when a page fills its limit, so a continue token is handed out only when
// there is something left to read.
func hasMetadataAfter(conn *sqlite.Conn, path, cont string) (bool, error) {
	_, _, kind, _, namespace, _ := K8sPathToKeys(path)
	found := false
	observeStmt("hasMetadataAfter")
	err := sqlitex.Execute(conn,
		`SELECT 1 FROM metadata
				WHERE kind = :kind
					AND (:namespace = '' OR namespace = :namespace)
					AND rowid > :cont
					AND is_time_series = 0
				LIMIT 1`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":cont": cont},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				found = true
				return nil
			},
		})
	if err != nil {
		return false, fmt.Errorf("look for more rows: %w", err)
	}
	return found, nil
}

func listNamespaces(conn *sqlite.Conn) ([]string, error) {
	var namespaces []string
	observeStmt("listNamespaces")
	err := sqlitex.Execute(conn,
		`SELECT DISTINCT namespace FROM metadata
				WHERE namespace != ''`,
		&sqlitex.ExecOptions{
			ResultFunc: func(stmt *sqlite.Stmt) error {
				namespace := stmt.ColumnText(0)
				namespaces = append(namespaces, namespace)
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	return namespaces, nil
}

// DeleteTimeSeriesContainerEntries deletes all time series entries for a completed container.
func DeleteTimeSeriesContainerEntries(conn *sqlite.Conn, path string) error {
	_, _, kind, _, namespace, name := K8sPathToKeys(path)
	kind = NormalizeContainerProfileKind(kind)
	observeStmt("DeleteTimeSeriesContainerEntries")
	err := sqlitex.Execute(conn,
		`DELETE FROM time_series
					WHERE kind = ?
						AND namespace = ?
						AND name = ?`,
		&sqlitex.ExecOptions{
			Args: []any{kind, namespace, name},
		})
	if err != nil {
		return fmt.Errorf("delete all time series entries: %w", err)
	}
	return nil
}

// ListTimeSeriesContainers retrieves time series containers for a given path.
func ListTimeSeriesContainers(conn *sqlite.Conn, path string) (map[string][]softwarecomposition.TimeSeriesContainers, error) {
	containers := make(map[string][]softwarecomposition.TimeSeriesContainers)
	_, _, kind, _, namespace, name := K8sPathToKeys(path)
	observeStmt("ListTimeSeriesContainers")
	err := sqlitex.Execute(conn,
		`SELECT seriesID, tsSuffix, reportTimestamp, status, completion, previousReportTimestamp, hasData
				FROM time_series
				WHERE kind = :kind
					AND namespace = :namespace
					AND name = :name
				ORDER BY reportTimestamp DESC`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":name": name},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				seriesID := stmt.ColumnText(0)
				tsSuffix := stmt.ColumnText(1)
				reportTimestamp := stmt.ColumnText(2)
				status := stmt.ColumnText(3)
				completion := stmt.ColumnText(4)
				previousReportTimestamp := stmt.ColumnText(5)
				hasData := stmt.ColumnBool(6)
				if _, ok := containers[seriesID]; !ok {
					containers[seriesID] = make([]softwarecomposition.TimeSeriesContainers, 0)
				}

				// Create a new TimeSeriesContainers instance and append it to the list
				containers[seriesID] = append(containers[seriesID], softwarecomposition.TimeSeriesContainers{
					Completion:              completion,
					HasData:                 hasData,
					PreviousReportTimestamp: previousReportTimestamp,
					ReportTimestamp:         reportTimestamp,
					Status:                  status,
					TsSuffix:                tsSuffix,
				})
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("list time series containers: %w", err)
	}
	return containers, nil
}

// ListTimeSeriesExpired cleans up time series containers which are older than d.
func ListTimeSeriesExpired(conn *sqlite.Conn, d time.Duration) ([]string, error) {
	var keys []string
	if d <= 0 {
		return keys, nil
	}
	// Compare in UTC to match UTC time.Time.String report timestamps.
	threshold := time.Now().UTC().Add(-d).String()
	observeStmt("ListTimeSeriesExpired")
	err := sqlitex.Execute(conn,
		`SELECT kind, namespace, name
				FROM time_series
				WHERE reportTimestamp < ?`,
		&sqlitex.ExecOptions{
			Args: []any{threshold},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				kind := stmt.ColumnText(0)
				ns := stmt.ColumnText(1)
				name := stmt.ColumnText(2)
				keys = append(keys, K8sKeysToPath("", "spdx.softwarecomposition.kubescape.io", kind, "", ns, name))
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("list ts expired: %w", err)
	}
	return keys, nil
}

// ListTimeSeriesWithData retrieves all time series keys that have data.
func ListTimeSeriesWithData(conn *sqlite.Conn) ([]string, error) {
	var keys []string
	observeStmt("ListTimeSeriesWithData")
	err := sqlitex.Execute(conn,
		`SELECT kind, namespace, name
				FROM time_series
				WHERE hasData == 1;`,
		&sqlitex.ExecOptions{
			ResultFunc: func(stmt *sqlite.Stmt) error {
				kind := stmt.ColumnText(0)
				ns := stmt.ColumnText(1)
				name := stmt.ColumnText(2)
				keys = append(keys, K8sKeysToPath("", "spdx.softwarecomposition.kubescape.io", kind, "", ns, name))
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("list ts with data: %w", err)
	}
	return keys, nil
}

// ReadMetadata reads metadata for the given path and returns it as a byte slice.
func ReadMetadata(conn *sqlite.Conn, path string) ([]byte, error) {
	kind, namespace, name := objectRowKey(path)
	var metadataJSON string
	observeStmt("ReadMetadata")
	err := sqlitex.Execute(conn,
		`SELECT metadata FROM metadata
				WHERE kind = :kind
				  AND namespace = :namespace
				  AND name = :name`,
		&sqlitex.ExecOptions{
			Named: map[string]any{":kind": kind, ":namespace": namespace, ":name": name},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				metadataJSON = stmt.ColumnText(0)
				return nil
			},
		})
	if err != nil {
		return nil, fmt.Errorf("read metadata: %w", err)
	}
	if len(metadataJSON) == 0 {
		return nil, ErrMetadataNotFound
	}
	return []byte(metadataJSON), nil
}

func writeMetadata(conn *sqlite.Conn, path string, metadata runtime.Object) error {
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}
	return WriteJSON(conn, path, metadataJSON)
}

// WriteJSON writes the given JSON metadata to the database for the specified path.
func WriteJSON(conn *sqlite.Conn, path string, metadataJSON []byte) error {
	kind, namespace, name := objectRowKey(path)
	observeStmt("WriteJSON")
	err := sqlitex.Execute(conn,
		`INSERT OR REPLACE INTO metadata
				(kind, namespace, name, metadata) VALUES (?, ?, ?, ?)`,
		&sqlitex.ExecOptions{
			Args: []any{kind, namespace, name, metadataJSON},
		})
	if err != nil {
		return fmt.Errorf("insert metadata: %w", err)
	}
	return nil
}

// WriteTimeSeriesEntry writes a time series entry to the database.
func WriteTimeSeriesEntry(conn *sqlite.Conn, kind, namespace, name, seriesID, tsSuffix, reportTimestamp, status, completion, previousReportTimestamp string, hasData bool) error {
	observeStmt("WriteTimeSeriesEntry")
	err := sqlitex.Execute(conn,
		`INSERT OR REPLACE INTO time_series
    			(kind, namespace, name, seriesID, tsSuffix, reportTimestamp, status, completion, previousReportTimestamp, hasData)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		&sqlitex.ExecOptions{
			Args: []any{kind, namespace, name, seriesID, tsSuffix, reportTimestamp, status, completion, previousReportTimestamp, hasData},
		})
	if err != nil {
		return fmt.Errorf("insert time series entry: %w", err)
	}
	return nil
}

// ReplaceTimeSeriesContainerEntries replaces time series entries for a given path and seriesID.
func ReplaceTimeSeriesContainerEntries(conn *sqlite.Conn, path, seriesID string, deleteTimeSeries []string, newTimeSeries []softwarecomposition.TimeSeriesContainers) error {
	_, _, kind, _, namespace, name := K8sPathToKeys(path)
	// FIXME we can probably optimize this, rather than deleting everything to add it back.
	//
	// Whatever that optimisation is, the DELETE below MUST stay scoped to
	// (kind, namespace, name, seriesID, tsSuffix IN deleteTimeSeries), the
	// suffix list the consolidation pass read: a row that lands after the
	// pass's ListTimeSeriesContainers is neither deleted nor merged and
	// survives to the next tick. Rewriting it as predicate-scoped (by status,
	// by timestamp, or whole-key) turns the pass into a data-loss bug. This is
	// also the ONLY time_series delete on the consolidation path: on a
	// terminal branch newTimeSeries is empty and this statement deletes
	// exactly the listed rows of that one series -- the rows of an unreached
	// series, and their objects, are reclaimed by the frozen gate next tick.
	// The re-insert is INSERT OR REPLACE (WriteTimeSeriesEntry), idempotent.
	// delete old profiles
	tsSuffixes, err := json.Marshal(deleteTimeSeries)
	if err != nil {
		return fmt.Errorf("failed to marshal tsSuffixes: %w", err)
	}
	observeStmt("ReplaceTimeSeriesContainerEntries")
	err = sqlitex.Execute(conn,
		`DELETE FROM time_series
				WHERE kind = ?
					AND namespace = ?
					AND name = ?
					AND seriesID = ?
					AND tsSuffix IN (SELECT value FROM json_each(?))`,
		&sqlitex.ExecOptions{
			Args: []any{kind, namespace, name, seriesID, string(tsSuffixes)},
		})
	if err != nil {
		return fmt.Errorf("delete time series entries: %w", err)
	}
	// insert new profiles
	for _, profile := range newTimeSeries {
		err := WriteTimeSeriesEntry(conn, kind, namespace, name, seriesID, profile.TsSuffix, profile.ReportTimestamp, profile.Status, profile.Completion, profile.PreviousReportTimestamp, profile.HasData)
		if err != nil {
			return fmt.Errorf("insert profile: %w", err)
		}
	}
	return nil
}
