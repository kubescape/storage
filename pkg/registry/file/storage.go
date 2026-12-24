package file

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubescape/go-logger"
	"github.com/kubescape/go-logger/helpers"
	helpersv1 "github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/kubescape/storage/pkg/metrics"
	"github.com/kubescape/storage/pkg/registry/file/profileutil"
	"github.com/kubescape/storage/pkg/utils"
	"github.com/spf13/afero"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/storage"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitemigration"
	"zombiezen.com/go/sqlite/sqlitex"
)

const (
	DefaultStorageRoot       = "/data"
	GobExt                   = ".g"
	MetadataExt              = ".m"
	SchemaVersion            = int64(1)
	StorageV1Beta1ApiVersion = "spdx.softwarecomposition.kubescape.io/v1beta1"
	connKey                  = "conn"
	operationNotSupportedMsg = "operation not supported"
)

var (
	// ObjectCompletedError and ObjectTooLargeError are the very values of
	// profileutil.ErrObjectCompleted and profileutil.ErrObjectTooLarge, so
	// errors.Is matches either name.
	ObjectCompletedError = profileutil.ErrObjectCompleted
	ObjectTooLargeError  = profileutil.ErrObjectTooLarge
	// ErrProfileFrozen is returned by consolidation's save when the persisted
	// base ContainerProfile is already Completed/Full: nothing updates such a
	// profile (softwarecomposition.IsCompletedFull).
	ErrProfileFrozen = errors.New("profile is completed/full and cannot be updated")
	// ErrGateRequiresSingleWriter is returned by Create/GuaranteedUpdate on a
	// StorageImpl that shares the write gate while singleWriterEnabled is
	// false: that combination would route every REST write through
	// CreateWithConn/GuaranteedUpdateWithConn holding a pool connection while
	// queued on the gate (write-gate-sharing §3.3). main.go refuses the
	// configuration at startup; this catches a test flipping the package
	// variable directly.
	ErrGateRequiresSingleWriter = errors.New("storage: the shared write gate requires the single-writer path (singleWriterEnabled=false is refused)")
)

// gatedWrite is the one helper every legacy write site runs its SQL through
// (write-gate-sharing §3.1). With no gate it is today's code, byte for byte:
// bare autocommit statements (txn=false, W3–W9) or the savepoint the site
// has today (txn=true, W1/W2) on the caller's connection. With a gate, both
// are BEGIN IMMEDIATE … COMMIT on the gate's connection and conn is ignored;
// fn receives the gate-marked ctx and must thread it into anything it calls
// (INV-1′: no lock, no pool take, no processor, no dispatch, no gob, no exec;
// one same-directory rename of an already-written file is the one exemption).
func gatedWrite(gate *writeGate, ctx context.Context, conn *sqlite.Conn, priority writePriority, path, kind string, txn bool, fn func(ctx context.Context, conn *sqlite.Conn) error) error {
	if gate == nil {
		if !txn {
			return fn(ctx, conn)
		}
		release := sqlitex.Save(conn)
		err := fn(ctx, conn)
		release(&err)
		return err
	}
	return gate.run(ctx, priority, path, kind, fn)
}

// SetWriteGate hands the StorageImpl the process's shared write gate (nil =
// legacy behaviour, no gate). Called once at wiring time, before traffic.
func (s *StorageImpl) SetWriteGate(gate *WriteGate) {
	s.gate = gate
}

func (s *StorageImpl) write(ctx context.Context, conn *sqlite.Conn, priority writePriority, path, kind string, txn bool, fn func(ctx context.Context, conn *sqlite.Conn) error) error {
	return gatedWrite(s.gate, ctx, conn, priority, path, kind, txn, fn)
}

// lockTimeout is the hardcoded backstop for lock acquisition. It sits well under the
// ~60s outer apiserver request deadline so a contended request fails fast with a
// Retry-After signal instead of hanging to the full request timeout.
//
// NOTE: this is a package-level var, not a const, so unit tests can shrink it to a few
// milliseconds and exercise the real timeout path without a real 5s wait. It is never
// mutated at runtime; only tests override it (and restore it via defer).
var lockTimeout = 5 * time.Second

// DefaultPoolTimeout is the value poolTimeout takes when SetPoolTimeout is never called
// (or is called with a non-positive duration). It is also the default value of the
// config.Config.PoolTimeout knob when unset — see pkg/config.
const DefaultPoolTimeout = 15 * time.Second

// poolTimeout is the backstop for acquiring a *sqlite.Conn from the pool. It used
// to be a full minute (long enough that a pool-exhaustion stall would blow past the k8s
// apiserver's own outer non-long-running-request timeout, typically ~34s, before this
// package's own error ever had a chance to fire) and is now bounded the same way lockTimeout
// bounds lock acquisition: well under that outer deadline, with the same fail-fast
// ServerTimeout+Retry-After signal on expiry instead of an opaque "take connection" error.
//
// NOTE: package-level var, not const, for the same test-overridability reason as lockTimeout.
// Operators tune it via config.Config.PoolTimeout (see docs/features/storage-lock-pool-metrics.md),
// applied at startup through SetPoolTimeout; tests may still reassign it directly.
var poolTimeout = DefaultPoolTimeout

// SetPoolTimeout configures the pool-acquisition backstop applied by poolContext. A
// non-positive timeout resets it to DefaultPoolTimeout. It is intended to be called once,
// at startup, before the storage backend starts serving requests (see main.go, mirroring
// how SqlitePoolSize/SqliteBusyTimeout are threaded into NewPool).
func SetPoolTimeout(timeout time.Duration) {
	if timeout <= 0 {
		timeout = DefaultPoolTimeout
	}
	poolTimeout = timeout
}

// newContentionTimeoutError returns a ServerTimeout (HTTP 500, Reason=ServerTimeout) carrying
// a positive RetryAfterSeconds so the apiserver emits a Retry-After header that client-go's
// retry logic honors. It is used for both lock acquisition (s.locks.Lock/RLock) and
// connection-pool acquisition (s.pool.Take) timeouts: both are internal contention points
// that should fail fast with the same backoff-friendly signal rather than hang to the outer
// request deadline. op is "create"/"get"/"update"/"delete"/"list".
//
// The underlying err (e.g. context.DeadlineExceeded from the child context) is folded into
// the observability trail rather than discarded: log it at Debug with the op/key so a
// contended-vs-cancelled acquisition can be told apart post-hoc. NewServerTimeout does not
// take a wrapped cause, so err is logged here (not embedded in the StatusError).
//
// If err is context.Canceled (the caller's own ctx was cancelled, e.g. a client disconnect,
// rather than our lockTimeout/poolTimeout child context expiring), a Retry-After signal is
// misleading -- there is no client left to retry -- so this returns a plain InternalError
// without one instead of ServerTimeout.
func newContentionTimeoutError(op, key string, err error) *apierrors.StatusError {
	if errors.Is(err, context.Canceled) {
		logger.L().Debug("acquisition cancelled",
			helpers.String("op", op), helpers.String("key", key), helpers.Error(err))
		return apierrors.NewInternalError(fmt.Errorf("%s %s: acquisition cancelled: %w", op, key, err))
	}
	logger.L().Debug("acquisition timed out",
		helpers.String("op", op), helpers.String("key", key), helpers.Error(err))
	return apierrors.NewServerTimeout(
		schema.GroupResource{Group: softwarecomposition.GroupName, Resource: resourceFromKey(key)},
		op, 1)
}

// connAttemptTimeout bounds a single pool.Take attempt inside
// acquireLockedConn's lock-then-connection retry loop. It must stay well
// under lockTimeout so a lock can be released and retried several times
// within the overall poolTimeout budget, rather than pinning the lock while
// blocking indefinitely on pool.Take -- see .omc/plans/storage-locking-rewrite.md,
// Phase 1 step 1 (RC1: connection-before-lock ordering).
//
// NOTE: package-level var, not const, for the same test-overridability reason
// as lockTimeout/poolTimeout.
var connAttemptTimeout = 250 * time.Millisecond

// lockReleaseYield is how long acquireLockedConn stays off the key lock after
// releasing it to retry a connection. MapMutex lets a writer barge past a
// waiting reader, so a release followed immediately by re-acquisition would
// never be observable to the reader that holds the last pool connection and
// needs RLock(key) to finish; this window lets it in. Package-level var for the
// same test-overridability reason as connAttemptTimeout.
var lockReleaseYield = 5 * time.Millisecond

// acquireLockedConn implements RC1's corrected lock-then-connection ordering
// for the single-key, connection-less REST entry points (Get, Delete): it
// acquires the per-key lock via acquire first, then attempts a pool
// connection within a short, bounded sub-window (connAttemptTimeout). If no
// connection is available in that window, it releases the lock (via
// release) and retries from lock acquisition -- it never blocks
// indefinitely on a connection while holding the lock, which is what let a
// stalled lock wait pin an idle pool connection before this fix (previously,
// these wrappers took a connection first and only acquired the lock inside
// the *WithConn core, so the connection sat idle for the whole lock wait).
//
// ctx is the caller's real request context, used for two independent
// purposes with different lifetimes:
//   - It parents the "waiting for lock" trace span (so it nests under the
//     caller's own request span rather than showing up as an orphaned root)
//     and, via the internal budgetCtx below, lets a caller's own
//     cancellation (client disconnect) abort a stalled lock/connection wait
//     early instead of always running the full poolTimeout budget.
//   - It is the interrupt source rebound onto the returned connection (see
//     below), so the connection stays valid for as long as the caller
//     actually holds it -- which can outlast the bounded acquisition budget
//     itself (e.g. a slow decode after a long lock wait).
//
// The overall lock+connection retry budget is internally bounded to
// poolTimeout via budgetCtx (context.WithTimeout(ctx, poolTimeout)), not tied
// to ctx's own (possibly absent, possibly much longer) deadline. This is
// required, not optional: TestStorageImpl_PoolContentionReturnsServerTimeout
// calls with context.Background() (no deadline); context.WithTimeout always
// adds its own deadline regardless of the parent's, so the shrunk poolTimeout
// still applies and that test still times out rather than hanging forever.
// Each lock-acquisition attempt is separately bounded by lockTimeout (nested
// under budgetCtx, so it can only ever be shorter, never longer, than the
// remaining overall budget) -- this keeps
// TestStorageImpl_LockContentionReturnsServerTimeout's shrunk lockTimeout
// still failing fast on a genuinely contended key lock.
//
// A retrying goroutine re-enters lock acquisition through acquire's normal
// path on every attempt; it relies on pkg/utils/mutex.go's MapMutex.Lock
// fast-path fix (checking pendingWriters, mirroring RLock's own check) so
// that a rapid stream of retries here cannot barge ahead of another,
// already-queued writer indefinitely (e.g. the consolidation path, which
// holds a connection while blocked on the same key's write lock).
//
// On success, the caller owns both the lock (must call release(key)) and
// the connection (must call s.pool.Put(conn)).
func (s *StorageImpl) acquireLockedConn(ctx context.Context, op, key string, acquire func(context.Context, string) error, release func(string)) (*sqlite.Conn, error) {
	budgetCtx, budgetCancel := context.WithTimeout(ctx, poolTimeout)
	defer budgetCancel()
	for {
		_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
		beforeLock := time.Now()
		lockCtx, lockCancel := context.WithTimeout(budgetCtx, lockTimeout)
		lockErr := acquire(lockCtx, key)
		lockCancel()
		spanLock.End()
		lockDuration := time.Since(beforeLock)
		if lockErr != nil {
			metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, lockDuration)
			return nil, newContentionTimeoutError(op, key, lockErr)
		}
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, lockDuration)
		if lockDuration > time.Second {
			logger.L().Debug(op, helpers.String("key", key), helpers.String("lockDuration", lockDuration.String()))
		}

		beforePool := time.Now()
		connCtx, connCancel := context.WithTimeout(budgetCtx, connAttemptTimeout)
		conn, connErr := s.pool.Take(connCtx)
		if connErr == nil {
			metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))
			// Pool.Take binds the returned conn's interrupt source to
			// connCtx (see sqlitex.Pool.Take/sqlite.Conn.SetInterrupt) --
			// cancelling connCtx immediately below would otherwise mark
			// conn permanently interrupted for its entire subsequent use.
			// Rebind to the caller's real, full-lifetime ctx (alive for as
			// long as the caller holds the connection -- unlike budgetCtx,
			// which expires at poolTimeout regardless of whether the caller
			// is still legitimately using the connection) before releasing
			// connCtx.
			conn.SetInterrupt(ctx.Done())
			connCancel()
			return conn, nil
		}
		connCancel()
		metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))

		release(key)
		if budgetCtx.Err() != nil {
			return nil, newContentionTimeoutError(op, key, connErr)
		}
		yield := time.NewTimer(lockReleaseYield)
		select {
		case <-yield.C:
		case <-budgetCtx.Done():
			yield.Stop()
			return nil, newContentionTimeoutError(op, key, budgetCtx.Err())
		}
		// Overall budget not yet exhausted: loop back to lock acquisition.
		// connAttemptTimeout's own wait (pool.Take blocks up to its context
		// deadline when the pool is genuinely exhausted, per
		// sqlitemigration.Pool.Take) provides natural pacing between
		// retries, so no additional backoff is added here.
	}
}

// acquireConnThenLock is the write-side counterpart of acquireLockedConn for a
// gated delete that must read the stored object. It awaits the pool connection
// FIRST, holding no key lock, and only then queues for the key's write lock.
//
// Invariant: a goroutine is in (or repeatedly re-enters) the key's writer queue
// only while it already owns a pool connection. MapMutex.RLock refuses new
// readers while a writer is pending, so a writer that queued while the pool was
// exhausted would block a reader holding the last connection, which is the only
// goroutine that can free one. Here, pool exhaustion is waited out outside the
// key lock, so no writer can be pending on behalf of a connection it lacks and
// no yield or ordering between competing deleters can starve that reader.
//
// The lock wait is bounded by connAttemptTimeout per attempt: a holder of the
// key lock may itself be waiting for a connection this call holds, so on a
// short miss the connection is returned and the whole acquisition retried. The
// accumulated lock wait is capped at lockTimeout and the whole call at
// poolTimeout, and ctx cancellation aborts both.
//
// On success the caller owns the key write lock (s.locks.Unlock) and the
// connection (s.pool.Put).
//
// deleteConnWaitHook, when set by a test, is called just before each
// pool.Take so the test can tell a deleter has reached the connection wait.
var deleteConnWaitHook func()

func (s *StorageImpl) acquireConnThenLock(ctx context.Context, op, key string) (*sqlite.Conn, error) {
	budgetCtx, budgetCancel := context.WithTimeout(ctx, poolTimeout)
	defer budgetCancel()
	var lockWaited time.Duration
	for {
		if deleteConnWaitHook != nil {
			deleteConnWaitHook()
		}
		beforePool := time.Now()
		conn, err := s.pool.Take(budgetCtx)
		if err != nil {
			metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))
			return nil, newContentionTimeoutError(op, key, err)
		}
		metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))

		_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
		beforeLock := time.Now()
		attempt := min(connAttemptTimeout, lockTimeout-lockWaited)
		lockCtx, lockCancel := context.WithTimeout(budgetCtx, attempt)
		lockErr := s.locks.Lock(lockCtx, key)
		lockCancel()
		spanLock.End()
		waited := time.Since(beforeLock)
		lockWaited += waited
		if lockErr == nil {
			metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, waited)
			// Pool.Take bound conn's interrupt to budgetCtx, which ends when
			// this call returns; rebind to the caller's ctx for its real use.
			conn.SetInterrupt(ctx.Done())
			return conn, nil
		}
		s.pool.Put(conn)
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, waited)
		if budgetCtx.Err() != nil || lockWaited >= lockTimeout {
			return nil, newContentionTimeoutError(op, key, lockErr)
		}
	}
}

// resourceFromKey extracts an approximate plural resource name from a storage key for use
// in the error's informational Details/message; correctness rides on RetryAfterSeconds, so
// an approximate resource string is acceptable.
func resourceFromKey(key string) string {
	_, _, kind, _, _, _ := K8sPathToKeys(key)
	kind = strings.ToLower(kind)
	if kind == "" {
		return "containerprofiles"
	}
	if !strings.HasSuffix(kind, "s") {
		kind += "s"
	}
	return kind
}

type objState struct {
	obj  runtime.Object
	meta *storage.ResponseMeta
	rev  int64
	data []byte
}

// StorageImpl offers a common interface for object marshaling/unmarshaling operations and
// hides all the storage-related operations behind it.
type StorageImpl struct {
	appFs     afero.Fs
	pool      *sqlitemigration.Pool
	locks     utils.MapMutex[string]
	processor Processor
	// writeMetadataFn is the metadata persistence step of saveObject; a field so
	// tests can inject failures to pin the atomic write order (issue #44).
	writeMetadataFn func(conn *sqlite.Conn, path string, metadata runtime.Object) error
	// renamePayloadFn is the payload visibility step of saveObject; a field so
	// tests can inject rename failures and pin the rollback contract.
	renamePayloadFn func(oldpath, newpath string) error
	root            string
	scheme          *runtime.Scheme
	versioner       storage.Versioner
	watchDispatcher *WatchDispatcher

	// writer is the single dedicated writer goroutine for the
	// singleWriterEnabled write path (see singlewriter.go). Lazily created on
	// first use via ensureWriter, so a StorageImpl built without a pool (e.g.
	// tests exercising unrelated paths) never spins up an unused goroutine.
	writer     *singleWriter
	writerOnce sync.Once

	// foreignKinds is the kind-ownership guard (design §5.6, INV-4): when set,
	// every full-object operation on a key whose kind segment it reports as
	// foreign is REFUSED with an InternalError instead of touching the shared
	// metadata row, the payload file or the time_series table. Set from
	// config.ContainerProfileSqliteBackend to IsContainerProfileKind, so a
	// mis-wired legacy path is a loud failure, never a silent self-repair
	// delete of a row the ObjectStore owns. Metadata-only reads (the shared
	// row both backends agree on) are not refused. nil = no guard.
	foreignKinds func(kind string) bool

	// gate is the process's shared write gate (write-gate-sharing §3): when
	// set, every write statement of this instance runs on the gate's
	// connection through write(); nil = today's code on pool connections.
	gate *writeGate
}

// SetForeignKinds installs the kind-ownership guard; nil removes it.
func (s *StorageImpl) SetForeignKinds(f func(kind string) bool) {
	s.foreignKinds = f
}

// kindOfKey returns the kind segment of a storage key ("/prefix/root/kind/…")
// or of getListWithSpec's relative "apiVersion/kind/…" path.
func kindOfKey(key string) string {
	if strings.HasPrefix(key, "/") {
		_, _, kind, _, _, _ := K8sPathToKeys(key)
		return kind
	}
	parts := strings.Split(key, "/")
	if len(parts) >= 2 {
		return parts[1]
	}
	return ""
}

// refuseForeign returns the guard's InternalError when key's kind is foreign
// to this instance, counting and logging the refusal.
func (s *StorageImpl) refuseForeign(op, key string) error {
	if s.foreignKinds == nil {
		return nil
	}
	kind := kindOfKey(key)
	if !s.foreignKinds(kind) {
		return nil
	}
	metrics.IncCPOwnershipRefusal(op)
	logger.L().Error("legacy StorageImpl refused an operation on a kind owned by another backend",
		helpers.String("op", op), helpers.String("kind", kind), helpers.String("key", key))
	return apierrors.NewInternalError(fmt.Errorf("storage: key %q has kind %q, which is owned by the ContainerProfile SQLite backend; the legacy file store refuses %s", key, kind, op))
}

func (s *StorageImpl) EnableResourceSizeEstimation(keysFunc storage.KeysFunc) error {
	return nil
}

// openPayloadFileWithFallback opens a payload file with O_DIRECT when supported
// and transparently retries without it when the filesystem returns an
// "unsupported" error (e.g. EINVAL on tmpfs/overlayfs).
func (s *StorageImpl) openPayloadFileWithFallback(path string, flag int, perm os.FileMode) (afero.File, error) {
	return openPayloadFileWithFallbackFs(s.appFs, path, flag, perm)
}

func (s *StorageImpl) Stats(_ context.Context) (storage.Stats, error) {
	return storage.Stats{}, fmt.Errorf("unimplemented")
}

func (s *StorageImpl) SetKeysFunc(_ storage.KeysFunc) {
	//TODO implement me
	panic("implement me")
}

func (s *StorageImpl) CompactRevision() int64 {
	//TODO implement me
	panic("implement me")
}

// StorageQuerier wraps the storage.Interface and adds some extra methods which are used by the storage implementation.
type StorageQuerier interface {
	storage.Interface
	CalculateChecksum(in runtime.Object) (string, error)
	GetByNamespace(ctx context.Context, apiVersion, kind, namespace string, listObj runtime.Object) error
	GetByCluster(ctx context.Context, apiVersion, kind string, listObj runtime.Object) error
}

var _ storage.Interface = (*StorageImpl)(nil)

var _ StorageQuerier = (*StorageImpl)(nil)

func NewStorageImpl(appFs afero.Fs, root string, pool *sqlitemigration.Pool, watchDispatcher *WatchDispatcher, scheme *runtime.Scheme) StorageQuerier {
	return NewStorageImplWithCollector(appFs, root, pool, watchDispatcher, scheme, DefaultProcessor{})
}

func NewStorageImplWithCollector(appFs afero.Fs, root string, conn *sqlitemigration.Pool, watchDispatcher *WatchDispatcher, scheme *runtime.Scheme, processor Processor) StorageQuerier {
	if watchDispatcher == nil {
		watchDispatcher = NewWatchDispatcher()
	}
	storageImpl := &StorageImpl{
		appFs:           appFs,
		pool:            conn,
		locks:           utils.NewMapMutex[string](),
		processor:       processor,
		writeMetadataFn: writeMetadata,
		root:            root,
		scheme:          scheme,
		versioner:       storage.APIObjectVersioner{},
		watchDispatcher: watchDispatcher,
	}
	processor.SetStorage(NewContainerProfileStorageImpl(storageImpl, conn))
	return storageImpl
}

func (s *StorageImpl) GetCurrentResourceVersion(_ context.Context) (uint64, error) {
	return 0, nil
}

func (s *StorageImpl) ReadinessCheck() error {
	return nil
}

// Versioner Returns Versioner associated with this interface.
func (s *StorageImpl) Versioner() storage.Versioner {
	return s.versioner
}

func extractFields(obj runtime.Object, fields []string) runtime.Object {
	val := reflect.ValueOf(obj).Elem()
	ret := reflect.New(val.Type()).Interface().(runtime.Object)
	for _, name := range fields {
		field := val.FieldByName(name)
		if field.IsValid() {
			reflect.ValueOf(ret).Elem().FieldByName(name).Set(field)
		}
	}
	return ret
}

// makePayloadPath returns a path for the payload file
func makePayloadPath(path string) string {
	return path + GobExt
}

// makeTempPayloadPath hashes every temporary basename: mixing hashed and
// ordinary names would let a long name collide with an object named after its
// digest. The digest bounds filenames for the supported staging suffixes while
// leaving permanent names intact. Retain .g for migration staging recognition
// and the same directory for atomic rename into the final path.
func makeTempPayloadPath(finalPayloadPath, suffix string) string {
	base := filepath.Base(finalPayloadPath)
	digest := sha256.Sum256([]byte(base))
	return filepath.Join(filepath.Dir(finalPayloadPath), fmt.Sprintf("%x%s%s", digest, GobExt, suffix))
}

// IsPayloadFile returns true if a given file at `path` is an object payload file, else false
func IsPayloadFile(path string) bool {
	return strings.HasSuffix(path, GobExt)
}

// keyFromPayloadPath recovers the storage key a payload file's path was
// written to by makePayloadPath(root, key) (i.e. filepath.Join(root, key) +
// GobExt), given only the file's actual on-disk path and the root it was
// walked under. Reverses via filepath.Rel rather than slicing path at
// len(root): root's exact textual form (whether "/data", "/data/", ".", or
// "/") does not survive into path, which afero.Walk always reports as the
// filepath.Join'd, cleaned form -- slicing by byte length silently
// mis-derives the key whenever root's length doesn't match what Join
// actually consumed (a trailing slash overcounts by one; root "/" or "."
// each have their own off-by-one). Rel is exact for every root shape.
func keyFromPayloadPath(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", fmt.Errorf("relativize %s under %s: %w", path, root, err)
	}
	rel = strings.TrimSuffix(rel, GobExt)
	return "/" + filepath.ToSlash(rel), nil
}

func poolContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), poolTimeout)
}

func (s *StorageImpl) keyFromPath(path string) string {
	extension := filepath.Ext(path)
	return strings.TrimPrefix(strings.TrimSuffix(path, extension), s.root)
}

// saveObject persists obj (payload + SQLite metadata row) and, on success,
// fills metaOut with the full post-mutation obj (resourceVersion bumped,
// managedFields cleared, checksum annotation set) -- metaOut is the REST
// layer's "out" parameter (e.g. the object returned from Create/Update), so
// it must carry the same Spec/etc. that was actually persisted, not just the
// metadata subset written to SQLite.
//
// It also returns a metadata-only copy (ObjectMeta/SchemaVersion, no Spec)
// for callers to use as the lightweight watch-event object: watchers created
// without ResourceVersionFullSpec receive this reduced object instead of the
// full one, to avoid bloating watch traffic with large Spec payloads.
//
// The metadata row and the payload rename commit together through write()
// (W2 of write-gate-sharing §3.2): today's savepoint on conn with no gate,
// the gate's transaction with one. priority and path label the hold —
// legacy_commit from the REST paths, migrate from the gob-migration rewrites.
func (s *StorageImpl) saveObject(ctx context.Context, conn *sqlite.Conn, key string, obj runtime.Object, metaOut runtime.Object, checksum string, priority writePriority, path string) (runtime.Object, error) {
	// increment resourceVersion
	if version, err := s.versioner.ObjectResourceVersion(obj); err == nil {
		if err := s.versioner.UpdateObject(obj, version+1); err != nil {
			return nil, fmt.Errorf("set resourceVersion: %w", err)
		}
	}
	// remove managed fields
	managedFields := reflect.ValueOf(obj).Elem().FieldByName("ObjectMeta").FieldByName("ManagedFields")
	if managedFields.IsValid() {
		managedFields.Set(reflect.Zero(managedFields.Type()))
	}
	// calculate checksum
	if checksum == "" {
		var err error
		checksum, err = s.CalculateChecksum(obj)
		if err != nil {
			return nil, fmt.Errorf("calculate checksum: %w", err)
		}
	}
	// add checksum to annotations
	if anno := obj.(metav1.Object).GetAnnotations(); anno == nil {
		obj.(metav1.Object).SetAnnotations(map[string]string{helpersv1.SyncChecksumMetadataKey: checksum})
	} else {
		anno[helpersv1.SyncChecksumMetadataKey] = checksum
	}
	// prepare path
	p := filepath.Join(s.root, key)
	if err := s.appFs.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}
	// Atomic write order (issue #44): stage the payload in a temp file, commit
	// the metadata, and only then rename the payload into place. A failing
	// metadata step must leave the served payload untouched — the old code
	// truncated the real payload first, so a lock/interrupt during the metadata
	// insert left GET (new payload) and LIST/RV (old metadata) permanently
	// divergent.
	finalPayloadPath := makePayloadPath(p)
	tmpPayloadPath := makeTempPayloadPath(finalPayloadPath, ".t")
	payloadFile, err := s.openPayloadFileWithFallback(tmpPayloadPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("open payload file: %w", err)
	}
	directIOWriter := NewDirectIOWriter(payloadFile)

	// write payload
	stampPortZero(obj)
	defer restorePortZero(obj)
	payloadEncoder := gob.NewEncoder(directIOWriter)
	if err := payloadEncoder.Encode(obj); err != nil {
		_ = directIOWriter.Close()
		_ = payloadFile.Close()
		return nil, fmt.Errorf("encode payload: %w", err)
	}
	if err := directIOWriter.Close(); err != nil {
		_ = payloadFile.Close()
		return nil, fmt.Errorf("close directIOWriter: %w", err)
	}
	if err := payloadFile.Close(); err != nil {
		return nil, fmt.Errorf("close payload file: %w", err)
	}

	// extract metadata (for the SQLite row and as the lightweight watch-event object)
	metadata := extractFields(obj, []string{"ObjectMeta", "SchemaVersion"})
	// Metadata and payload visibility commit together: the metadata write runs
	// in a savepoint that is rolled back if the payload rename fails, so
	// neither side can outlive the other. The staged file is removed on any
	// failure.
	writeMeta := s.writeMetadataFn
	if writeMeta == nil {
		writeMeta = writeMetadata
	}
	renamePayload := s.renamePayloadFn
	if renamePayload == nil {
		renamePayload = s.appFs.Rename
	}
	observeStmt("Save:saveObject")
	err = s.write(ctx, conn, priority, path, resourceFromKey(key), true, func(_ context.Context, conn *sqlite.Conn) error {
		if werr := writeMeta(conn, key, metadata); werr != nil {
			return fmt.Errorf("write metadata: %w", werr)
		}
		renameStart := time.Now()
		if rerr := renamePayload(tmpPayloadPath, finalPayloadPath); rerr != nil {
			return fmt.Errorf("rename payload into place: %w", rerr)
		}
		metrics.ObserveSqliteWriteHoldStep(path, "rename", time.Since(renameStart))
		return nil
	})
	if err != nil {
		_ = s.appFs.Remove(tmpPayloadPath)
		return nil, err
	}
	// eventually fill metaOut with the full persisted object (Spec included) --
	// see the doc comment above for why this must NOT be the metadata-only copy.
	//
	// This is a shallow struct copy: metaOut and obj end up sharing any
	// reference-typed data reachable from Spec (slices, maps, pointers), not
	// just ObjectMeta as before. That's harmless as long as nothing mutates
	// either in place afterward expecting the other to stay untouched -- every
	// current caller either doesn't touch obj again after this point, or only
	// reads it (see saveObject's callers and WatchDispatcher.notify, which
	// fans the same obj/metaOut references out to multiple watchers without
	// copying). If a future caller ever needs to mutate one post-save, it
	// must deep-copy first.
	if metaOut != nil {
		val := reflect.ValueOf(metaOut)
		if val.Kind() == reflect.Ptr {
			// Dereference the pointer
			val = val.Elem()
		}
		val.Set(reflect.ValueOf(obj).Elem())
	}
	return metadata, nil
}

// sameStoredContent ignores request bookkeeping when deciding whether an update
// needs a write. All write paths discard managedFields. TypeMeta describes the
// request representation, not a content change (the native backend may persist
// it). Kubernetes semantic equality also treats nil and empty collections alike.
func sameStoredContent(stored, incoming runtime.Object) bool {
	// Storage objects are pointers to structs with embedded ObjectMeta/TypeMeta.
	// Shallow copies let us replace those fields without mutating the caller's
	// objects or copying their potentially large, read-only specs.
	copies := [2]runtime.Object{}
	for i, obj := range []runtime.Object{stored, incoming} {
		copy := reflect.New(reflect.TypeOf(obj).Elem())
		copy.Elem().Set(reflect.ValueOf(obj).Elem())
		copies[i] = copy.Interface().(runtime.Object)
		if m, ok := copies[i].(metav1.Object); ok {
			m.SetManagedFields(nil)
		}
	}
	copies[0].GetObjectKind().SetGroupVersionKind(copies[1].GetObjectKind().GroupVersionKind())
	return equality.Semantic.DeepEqual(copies[0], copies[1])
}

// Create adds a new object at a key unless it already exists. 'ttl' is time-to-live
// in seconds (and is ignored). If no error is returned and out is not nil, out will be
// set to the read value from database.
func (s *StorageImpl) Create(ctx context.Context, key string, obj, metaOut runtime.Object, _ uint64) error {
	if singleWriterEnabled {
		return s.createSingleWriter(ctx, key, obj, metaOut, priorityHigh)
	}
	if s.gate != nil {
		if err := s.refuseForeign("create", key); err != nil {
			return err
		}
		return ErrGateRequiresSingleWriter
	}
	poolCtx, cancel := poolContext()
	defer cancel()
	beforePool := time.Now()
	conn, err := s.pool.Take(poolCtx)
	if err != nil {
		metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))
		return newContentionTimeoutError("create", key, err)
	}
	metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))
	defer s.pool.Put(conn)
	return s.CreateWithConn(ctx, conn, key, obj, metaOut, 0)
}

func (s *StorageImpl) CreateWithConn(ctx context.Context, conn *sqlite.Conn, key string, obj, metaOut runtime.Object, _ uint64) error {
	if err := s.refuseForeign("create", key); err != nil {
		return err
	}
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.Create")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
	beforeLock := time.Now()
	lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
	defer lockCancel()
	err := s.locks.Lock(lockCtx, key)
	spanLock.End()
	lockDuration := time.Since(beforeLock)
	if err != nil {
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, lockDuration)
		return newContentionTimeoutError("create", key, err)
	}
	metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, lockDuration)
	defer s.locks.Unlock(key)
	if lockDuration > time.Second {
		logger.L().Debug("Create", helpers.String("key", key), helpers.String("lockDuration", lockDuration.String()))
	}
	// check if object already exists
	if _, err := s.appFs.Stat(makePayloadPath(filepath.Join(s.root, key))); err == nil {
		return storage.NewKeyExistsError(key, 0)
	}
	// Flag-off objects can exist solely in SQLite. Check under the key lock
	// before a legacy write can replace their metadata; the single-writer
	// Create path performs its own commit-time database check.
	visible, err := isFallbackVisible(conn, key)
	if err != nil {
		// Fail closed: never overwrite a key we could not check.
		logger.L().Ctx(ctx).Error("Create - fallback existence check failed", helpers.Error(err), helpers.String("key", key))
		return fmt.Errorf("create existence check: %w", err)
	}
	if visible {
		return storage.NewKeyExistsError(key, 0)
	}
	// resourceVersion should not be set on create
	if version, err := s.versioner.ObjectResourceVersion(obj); err == nil && version != 0 {
		msg := "resourceVersion should not be set on objects to be created"
		logger.L().Ctx(ctx).Error(msg)
		return errors.New(msg)
	}
	// add conn to context
	ctx = context.WithValue(ctx, connKey, conn)
	// call processor on object to be saved
	if err := preSaveForCreate(ctx, s.processor, key, obj); err != nil {
		return err
	}
	// save object
	metaEvent, err := s.saveObject(ctx, conn, key, obj, metaOut, "", priorityHigh, holdPathLegacyCommit)
	if err != nil {
		logger.L().Ctx(ctx).Error("Create - save object failed", helpers.Error(err), helpers.String("key", key))
		return err
	}
	// call processor on saved object
	if err := s.processor.AfterCreate(ctx, obj); err != nil {
		return fmt.Errorf("processor.AfterCreate: %w", err)
	}
	// publish event to watchers
	s.watchDispatcher.Added(key, metaEvent, obj)
	return nil
}

// Delete removes the specified key and returns the value that existed at that spot.
// If key didn't exist, it will return NotFound storage error.
// If 'cachedExistingObject' is non-nil, it can be used as a suggestion about the
// current version of the object to avoid read operation from storage to get it.
// However, the implementations have to retry in case suggestion is stale.
// Delete implements RC1's lock-then-connection ordering directly (see
// acquireLockedConn): it does not call DeleteWithConn, which keeps its own,
// unchanged connection-then-lock internal acquisition for its direct
// callers (none currently, but its signature/behavior is preserved as
// documented Phase 1 scope).
func (s *StorageImpl) Delete(ctx context.Context, key string, metaOut runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc, _ runtime.Object, _ storage.DeleteOptions) error {
	if s.gate != nil {
		return s.deleteGated(ctx, key, metaOut, preconditions, validateDeletion)
	}
	conn, err := s.acquireLockedConn(ctx, "delete", key, s.locks.Lock, s.locks.Unlock)
	if err != nil {
		return err
	}
	defer s.pool.Put(conn)
	defer s.locks.Unlock(key)

	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.Delete")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	return s.delete(ctx, conn, key, metaOut, preconditions, validateDeletion, nil, storage.DeleteOptions{})
}

// deleteGated is Delete under the shared gate. The statements run on the
// gate's connection, so a plain delete holds the per-key lock only. A delete
// with preconditions or validation must first read the stored object: it takes
// the lock and a read connection through acquireConnThenLock (connection
// first, then lock), so it never queues for the key lock while blocked on an
// exhausted pool -- which would stall a list holding the last connection while
// waiting for the same key, however many deleters contend.
// The read connection is returned before the gated delete is queued; the key
// lock is kept throughout, so the object checked is the object deleted.
func (s *StorageImpl) deleteGated(ctx context.Context, key string, metaOut runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc) error {
	if err := s.refuseForeign("delete", key); err != nil {
		return err
	}
	if preconditions == nil && validateDeletion == nil {
		if err := s.lockKey(ctx, "delete", key, s.locks.Lock); err != nil {
			return err
		}
	} else {
		conn, err := s.acquireConnThenLock(ctx, "delete", key)
		if err != nil {
			return err
		}
		checkErr := s.checkDeletable(ctx, conn, key, metaOut, preconditions, validateDeletion)
		s.pool.Put(conn)
		if checkErr != nil {
			s.locks.Unlock(key)
			return checkErr
		}
	}
	defer s.locks.Unlock(key)
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.Delete")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	if err := s.deleteLocked(ctx, nil, key, metaOut); err != nil {
		return err
	}
	s.watchDispatcher.Deleted(key, metaOut)
	return nil
}

// lockKey is acquireLockedConn's lock step alone, for the gated paths that
// need no pool connection: acquire under lockTimeout with the same metrics
// and the same fail-fast error.
func (s *StorageImpl) lockKey(ctx context.Context, op, key string, acquire func(context.Context, string) error) error {
	_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
	beforeLock := time.Now()
	lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
	err := acquire(lockCtx, key)
	lockCancel()
	spanLock.End()
	lockDuration := time.Since(beforeLock)
	if err != nil {
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, lockDuration)
		return newContentionTimeoutError(op, key, err)
	}
	metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, lockDuration)
	if lockDuration > time.Second {
		logger.L().Debug(op, helpers.String("key", key), helpers.String("lockDuration", lockDuration.String()))
	}
	return nil
}

func (s *StorageImpl) DeleteWithConn(ctx context.Context, conn *sqlite.Conn, key string, metaOut runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc, _ runtime.Object, _ storage.DeleteOptions) error {
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.Delete")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
	beforeLock := time.Now()
	lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
	defer lockCancel()
	err := s.locks.Lock(lockCtx, key)
	spanLock.End()
	lockDuration := time.Since(beforeLock)
	if err != nil {
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, lockDuration)
		return newContentionTimeoutError("delete", key, err)
	}
	metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, lockDuration)
	defer s.locks.Unlock(key)
	if lockDuration > time.Second {
		logger.L().Debug("Delete", helpers.String("key", key), helpers.String("lockDuration", lockDuration.String()))
	}
	return s.delete(ctx, conn, key, metaOut, preconditions, validateDeletion, nil, storage.DeleteOptions{})
}

// deleteLocked is the SQLite and filesystem half of delete. It takes no lock,
// submits nothing, and blocks on nothing but conn -- a true runOnShard leaf.
// It does NOT dispatch the watch event: callers do that themselves, after
// releasing whatever they hold (shard turn, connection, per-key lock).
func (s *StorageImpl) deleteLocked(ctx context.Context, conn *sqlite.Conn, key string, metaOut runtime.Object) error {
	p := filepath.Join(s.root, key)
	if s.gate != nil {
		return s.deleteLockedGated(ctx, key, metaOut, p)
	}
	// The rows go in one savepoint and the payload file last: a row delete that fails
	// rolls the others back and returns with the object whole, so the caller can retry
	// the complete deletion and no watcher is told of a delete that did not happen.
	_, _, kind, _, _, _ := K8sPathToKeys(key)
	release := sqlitex.Save(conn)
	err := func() error {
		if err := DeletePayloads(conn, key); err != nil {
			return fmt.Errorf("delete payloads: %w", err)
		}
		if err := DeleteMetadata(conn, key, metaOut); err != nil {
			return fmt.Errorf("delete metadata: %w", err)
		}
		if IsContainerProfileKind(kind) {
			if err := DeleteTimeSeriesContainerEntries(conn, key); err != nil {
				return fmt.Errorf("delete time series entries: %w", err)
			}
		}
		return nil
	}()
	release(&err)
	if err != nil {
		logger.L().Ctx(ctx).Error("Delete - delete rows failed", helpers.Error(err), helpers.String("key", key))
		return err
	}
	// delete payload file
	if err := s.appFs.Remove(makePayloadPath(p)); err != nil {
		logger.L().Ctx(ctx).Error("Delete - remove json file failed", helpers.Error(err), helpers.String("key", key))
	}
	return nil
}

// deleteLockedGated is deleteLocked under the shared gate (W3): the row
// delete (and the time_series delete for a containerprofile) in one gated
// transaction with the deleted row's JSON captured raw; the payload Remove
// and the decode into metaOut after release (INV-1′). conn is not used: the
// caller may hold none (Delete) or one it keeps for reads (DeleteWithConn).
func (s *StorageImpl) deleteLockedGated(ctx context.Context, key string, metaOut runtime.Object, p string) error {
	_, _, kind, _, _, _ := K8sPathToKeys(key)
	var raw []byte
	err := s.write(ctx, nil, priorityHigh, holdPathLegacyDelete, resourceFromKey(key), false, func(_ context.Context, conn *sqlite.Conn) error {
		var derr error
		raw, derr = deleteMetadataRaw(conn, key)
		if derr != nil {
			return derr
		}
		if IsContainerProfileKind(kind) {
			if terr := DeleteTimeSeriesContainerEntries(conn, key); terr != nil {
				return fmt.Errorf("delete time series entries: %w", terr)
			}
		}
		return nil
	})
	if err != nil {
		logger.L().Ctx(ctx).Error("Delete - delete metadata failed", helpers.Error(err), helpers.String("key", key))
		return err
	}
	if rerr := s.appFs.Remove(makePayloadPath(p)); rerr != nil {
		logger.L().Ctx(ctx).Error("Delete - remove json file failed", helpers.Error(rerr), helpers.String("key", key))
	}
	if metaOut != nil && len(raw) > 0 {
		if uerr := json.Unmarshal(raw, metaOut); uerr != nil {
			return fmt.Errorf("delete metadata: %w", uerr)
		}
	}
	return nil
}

// delete runs with the per-key write lock held, so the object checked by
// checkDeletable cannot change before deleteLocked removes it.
func (s *StorageImpl) delete(ctx context.Context, conn *sqlite.Conn, key string, metaOut runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc, _ runtime.Object, _ storage.DeleteOptions) error {
	if err := s.refuseForeign("delete", key); err != nil {
		return err
	}
	if err := s.checkDeletable(ctx, conn, key, metaOut, preconditions, validateDeletion); err != nil {
		return err
	}
	if err := s.deleteLocked(ctx, conn, key, metaOut); err != nil {
		return err
	}
	// publish event to watchers
	s.watchDispatcher.Deleted(key, metaOut)
	return nil
}

// checkDeletable reads the stored object and applies the delete preconditions
// and validation to it, as etcd3's Delete does. It is a no-op when neither is
// supplied. The caller holds the per-key write lock, which every writer takes
// to commit, so the object cannot change before the caller deletes it. The
// gated Delete path holds no connection, so one is taken here (lock, then
// connection -- the order acquireLockedConn uses) for the read only.
func (s *StorageImpl) checkDeletable(ctx context.Context, conn *sqlite.Conn, key string, metaOut runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc) error {
	if preconditions == nil && validateDeletion == nil {
		return nil
	}
	v, err := conversion.EnforcePtr(metaOut)
	if err != nil {
		return fmt.Errorf("unable to convert output object to pointer: %v", err)
	}
	existing := reflect.New(v.Type()).Interface().(runtime.Object)
	if err := s.get(ctx, conn, key, storage.GetOptions{}, existing, hasWriteLock); err != nil {
		return err
	}
	return checkDeleteObject(ctx, key, existing, preconditions, validateDeletion)
}

// checkDeleteObject applies the delete preconditions, then the validation, to
// the stored object. Shared by every file-backed Delete implementation.
func checkDeleteObject(ctx context.Context, key string, existing runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc) error {
	if err := preconditions.Check(key, existing); err != nil {
		return err
	}
	if validateDeletion != nil {
		return validateDeletion(ctx, existing)
	}
	return nil
}

// Watch begins watching the specified key. Events are decoded into API objects,
// and any items selected by 'p' are sent down to returned watch.Interface.
// resourceVersion may be used to specify what version to begin watching,
// which should be the current resourceVersion, and no longer rv+1
// (e.g. reconnecting without missing any updates).
// If resource version is "0", this interface will get current object at given key
// and send it in an "ADDED" event, before watch starts.
func (s *StorageImpl) Watch(ctx context.Context, key string, opts storage.ListOptions) (watch.Interface, error) {
	_, span := otel.Tracer("").Start(ctx, "StorageImpl.Watch")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	// Namespace-scoped watches used to be rejected here (returning an idle,
	// event-free watch instead) to work around namespaces getting stuck in
	// Terminating -- but WatchDispatcher.Register/notify (watch.go) match
	// purely on path-prefix strings and have never treated a namespaced key
	// any differently from a cluster-scoped one, so a namespaced watch is
	// dispatched through the exact same code already proven correct for
	// cluster-scoped resources. See docs/features/namespace-watch-enabled.md.
	// TODO(ttimonen) Should we do ctx.WithoutCancel; or does the parent ctx lifetime match with expectations?
	sendFullObject := opts.ResourceVersion == softwarecomposition.ResourceVersionFullSpec
	if !wantsInitialEvents(opts) {
		nw := newWatcher(ctx, sendFullObject)
		s.watchDispatcher.Register(key, nw)
		return nw, nil
	}
	// Register before listing so a write landing while the list runs is buffered by the
	// watcher rather than missed; the replay drops what the list already contains.
	nw := newWatcherWithInitialEvents(ctx, sendFullObject, true)
	s.watchDispatcher.Register(key, nw)
	initial, err := buildInitialEvents(ctx, s, s.scheme, key, opts)
	if err != nil {
		nw.Stop()
		return nil, err
	}
	nw.initialCh <- initial
	return nw, nil
}

// Get unmarshals object found at key into objPtr. On a not found error, will either
// return a zero object of the requested type, or an error, depending on 'opts.ignoreNotFound'.
// Treats empty responses and nil response nodes exactly like a not found error.
// The returned contents may be delayed, but it is guaranteed that they will
// match 'opts.ResourceVersion' according 'opts.ResourceVersionMatch'.
// Get implements RC1's lock-then-connection ordering directly (see
// acquireLockedConn): it does not call GetWithConn, which keeps its own,
// unchanged connection-then-lock internal acquisition for its direct
// callers (the consolidation path in containerprofile_storage.go, which
// already holds a connection before calling it -- see that fix's
// documented exception).
func (s *StorageImpl) Get(ctx context.Context, key string, opts storage.GetOptions, objPtr runtime.Object) error {
	conn, err := s.acquireLockedConn(ctx, "get", key, s.locks.RLock, s.locks.RUnlock)
	if err != nil {
		return err
	}
	defer s.pool.Put(conn)
	defer s.locks.RUnlock(key)

	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.Get")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	return s.get(ctx, conn, key, opts, objPtr, hasReadLock)
}

func (s *StorageImpl) GetWithConn(ctx context.Context, conn *sqlite.Conn, key string, opts storage.GetOptions, objPtr runtime.Object) error {
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.Get")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
	beforeLock := time.Now()
	lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
	defer lockCancel()
	err := s.locks.RLock(lockCtx, key)
	spanLock.End()
	lockDuration := time.Since(beforeLock)
	if err != nil {
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, lockDuration)
		return newContentionTimeoutError("get", key, err)
	}
	metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, lockDuration)
	defer s.locks.RUnlock(key)
	if lockDuration > time.Second {
		logger.L().Debug("Get", helpers.String("key", key), helpers.String("lockDuration", lockDuration.String()))
	}
	return s.get(ctx, conn, key, opts, objPtr, hasReadLock)
}

// getLockState describes what lock the caller holds when invoking get(), so the
// migration path can manage locks correctly without crashing or deadlocking.
type getLockState int

const (
	noLock       getLockState = iota // caller holds no lock; migration acquires a temporary write lock
	hasReadLock                      // caller holds a read lock; migration upgrades to write lock then restores read lock
	hasWriteLock                     // caller already holds the write lock; migration runs without lock changes
)

// get is a helper function for Get to allow calls without locks from other methods that already have them
func (s *StorageImpl) get(ctx context.Context, conn *sqlite.Conn, key string, opts storage.GetOptions, objPtr runtime.Object, lockState getLockState) error {
	if strings.HasPrefix(key, sbomSyftKeyPrefix) {
		_, _, _, _, namespace, name := K8sPathToKeys(key)
		// A scoped alias can find the same SQLite row but points to a different
		// payload and lock. Reject it before reading metadata or the payload.
		if key != sbomSyftKey(namespace, name) || name == "" ||
			utils.PathSegmentProblem(namespace) != "" || utils.PathSegmentProblem(name) != "" {
			logger.L().Ctx(ctx).Warning("Get - invalid SBOMSyft key", helpers.String("key", key))
			if opts.IgnoreNotFound {
				return runtime.SetZeroValue(objPtr)
			}
			return storage.NewKeyNotFoundError(key, 0)
		}
	}
	if opts.ResourceVersion == softwarecomposition.ResourceVersionMetadata {
		// get metadata from SQLite
		metadata, err := ReadMetadata(conn, key)
		if err != nil {
			if errors.Is(err, ErrMetadataNotFound) {
				if opts.IgnoreNotFound {
					return runtime.SetZeroValue(objPtr)
				} else {
					return storage.NewKeyNotFoundError(key, 0)
				}
			} else {
				return fmt.Errorf("read metadata: %w", err)
			}
		}
		return json.Unmarshal(metadata, objPtr)
	}

	// The metadata-only branch above reads the shared row both backends agree
	// on; everything below touches the payload file and the self-repair
	// deletes, which a foreign kind's owner must never see (INV-4).
	if err := s.refuseForeign("get", key); err != nil {
		return err
	}

	// noLock callers perform unsynchronized file I/O by default.  Acquire a
	// temporary read lock so that a concurrent saveObject cannot truncate or
	// overwrite the file while we are decoding it.  The lock is released via
	// the deferred cleanup below; the migration path clears ownedRLock before
	// calling RUnlock itself so the defer becomes a no-op.
	ownedRLock := false
	if lockState == noLock {
		lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
		defer lockCancel()
		if err := s.locks.RLock(lockCtx, key); err != nil {
			return newContentionTimeoutError("get", key, err)
		}
		ownedRLock = true
		defer func() {
			if ownedRLock {
				s.locks.RUnlock(key)
			}
		}()
	}

	p := filepath.Join(s.root, key)
	payloadFile, err := s.openPayloadFileWithFallback(makePayloadPath(p), os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, afero.ErrFileNotFound) {
			// Prune the orphaned metadata row only if there is one. A DELETE
			// that matches no row still opens a write transaction and waits on
			// SQLite's write lock for the busy timeout, so a read of an absent
			// key must not issue it.
			if _, rerr := ReadMetadata(conn, key); rerr == nil {
				outcome, inspectionErr := s.inspectPayloadsFallback(conn, key, objPtr)
				if inspectionErr != nil {
					// An unreadable object is not absent. In particular,
					// IgnoreNotFound must not turn this into an empty object.
					return fmt.Errorf("get payloads fallback: %w", inspectionErr)
				}
				switch outcome {
				case fallbackServed:
					return nil
				case fallbackPrunable:
					_ = s.repairDeleteWithPayloads(ctx, conn, key)
				case fallbackIneligible:
					_ = s.repairDelete(ctx, conn, key)
				}
			} else if !errors.Is(rerr, ErrMetadataNotFound) {
				return fmt.Errorf("get fallback metadata: %w", rerr)
			}
			if opts.IgnoreNotFound {
				return runtime.SetZeroValue(objPtr)
			} else {
				return storage.NewKeyNotFoundError(key, 0)
			}
		}
		logger.L().Ctx(ctx).Error("Get - read file failed", helpers.Error(err), helpers.String("key", key))
		return err
	}
	defer func() {
		_ = payloadFile.Close()
	}()

	// Try normal decode first
	decoder := gob.NewDecoder(NewDirectIOReader(payloadFile))
	err = decodeGobPayload(decoder, objPtr)
	if err == nil {
		return nil
	}

	// If it fails with type error, or any other gob error, try external migration tool
	if strings.Contains(err.Error(), "gob: wrong type") || strings.Contains(err.Error(), "extra fields") {
		logger.L().Ctx(ctx).Info("Get - detected gob type mismatch, attempting external migration", helpers.Error(err), helpers.String("key", key))

		// Acquire a write lock before running the migration tool to prevent
		// concurrent migration attempts.  All lock transitions are explicit
		// (no deferred lock calls) so that errors can be checked and the lock
		// state is always well-defined on every return path.
		var migErr error
		switch lockState {
		case hasReadLock:
			// Drop the caller's read lock and upgrade to write lock.
			// After migration, restore the read lock so the caller's deferred
			// RUnlock (in GetWithConn) has a matching acquire.
			s.locks.RUnlock(key)
			if lockErr := s.locks.Lock(ctx, key); lockErr != nil {
				logger.L().Ctx(ctx).Error("Get - failed to acquire write lock for migration", helpers.Error(lockErr), helpers.String("key", key))
				s.restoreReadLock(ctx, key)
				return fmt.Errorf("failed to acquire write lock for migration: %w", lockErr)
			}
			migErr = s.migrateObjectUnlocked(ctx, conn, p, key, opts, objPtr)
			s.locks.Unlock(key)
			s.restoreReadLock(ctx, key)

		case noLock:
			// We hold a temporary read lock (ownedRLock=true); release it and
			// upgrade to write lock.  Do not re-acquire afterwards — there is
			// no outer caller expecting a read lock to be held.
			ownedRLock = false
			s.locks.RUnlock(key)
			if lockErr := s.locks.Lock(ctx, key); lockErr != nil {
				logger.L().Ctx(ctx).Error("Get - failed to acquire write lock for migration", helpers.Error(lockErr), helpers.String("key", key))
				return fmt.Errorf("failed to acquire write lock for migration: %w", lockErr)
			}
			migErr = s.migrateObjectUnlocked(ctx, conn, p, key, opts, objPtr)
			s.locks.Unlock(key)

		case hasWriteLock:
			// Already holding the write lock — just migrate.
			migErr = s.migrateObject(ctx, conn, p, key, opts, objPtr)
		}
		return migErr
	}

	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		// irrecoverable error, delete corresponding data
		_ = s.repairDelete(ctx, conn, key)
		_ = s.appFs.Remove(makePayloadPath(p))
		logger.L().Ctx(ctx).Error("Get - gob error, treating as corrupted and removing files", helpers.Error(err), helpers.String("key", key))
		if opts.IgnoreNotFound {
			return runtime.SetZeroValue(objPtr)
		} else {
			return storage.NewKeyNotFoundError(key, 0)
		}
	}
	logger.L().Ctx(ctx).Error("Get - gob unmarshal failed", helpers.Error(err), helpers.String("key", key))
	return err
}

// fallbackOutcome distinguishes a served object from the two read-repair
// cases. Inspection failures are returned separately and prohibit mutation.
type fallbackOutcome int

const (
	fallbackIneligible fallbackOutcome = iota // Preserve any recoverable payload.
	fallbackServed
	fallbackPrunable // A non-time-series legacy write superseded the payload.
)

// inspectPayloadsFallback is called only when the legacy file is missing.
// It serves a joined metadata/payloads row with non-NULL rv and no time-series
// marker. Query, decode, and conversion failures leave both rows untouched.
func (s *StorageImpl) inspectPayloadsFallback(conn *sqlite.Conn, key string, objPtr runtime.Object) (fallbackOutcome, error) {
	candidate, err := readFallbackCandidate(conn, key)
	if err != nil {
		return fallbackIneligible, err
	}
	if candidate == nil || candidate.isTimeSeries {
		return fallbackIneligible, nil
	}
	// Every legacy write clears rv. Its old SQL payload must not be served
	// after a lost file rename, and can be pruned at this missing-file site.
	if candidate.rvNull {
		return fallbackPrunable, nil
	}
	if !candidate.payloadsFound {
		return fallbackIneligible, nil
	}
	if s.scheme == nil {
		return fallbackIneligible, fmt.Errorf("no scheme to decode payloads body")
	}
	if err := decodePayloadBody(s.scheme, candidate.encoding, candidate.body, objPtr); err != nil {
		return fallbackIneligible, fmt.Errorf("decode payloads body: %w", err)
	}
	accessor, err := meta.Accessor(objPtr)
	if err != nil {
		return fallbackIneligible, fmt.Errorf("access payload metadata: %w", err)
	}
	// Use the authoritative columns, as cpexport does.
	accessor.SetResourceVersion(strconv.FormatInt(candidate.rv, 10))
	if candidate.uid != "" {
		accessor.SetUID(types.UID(candidate.uid))
	}
	logger.L().Debug("Get - payload file missing, served from the payloads row", helpers.String("key", key))
	return fallbackServed, nil
}

// isFallbackVisible checks the database fallback predicate without decoding.
// Even an eligible payload this binary cannot decode must block Create.
// Query errors are returned so callers cannot overwrite uninspected state.
func isFallbackVisible(conn *sqlite.Conn, key string) (bool, error) {
	candidate, err := readFallbackCandidate(conn, key)
	if err != nil {
		return false, err
	}
	if candidate == nil {
		return false, nil
	}
	return !candidate.rvNull && !candidate.isTimeSeries && candidate.payloadsFound, nil
}

// repairDelete is get()'s self-repair DELETE of a metadata row whose payload
// is missing, empty or unmigratable (W4/W5/W6a/W7a): a low-priority write on
// the repair path. The caller holds the key's read (or write) lock and its
// pool connection while queued — accepted for these cold paths
// (write-gate-sharing §3.3). The error is the caller's to swallow, as today.
//
// It deletes the metadata row and NOTHING else. In particular it must never
// touch the key's payloads row: this function is shared by all four of get()'s
// self-repair sites, three of which fire on an undecodable .g FILE (gob EOF,
// and the two migration-tool failures) where a perfectly valid native payload
// may sit next to the corrupt file. Those three sites are explicitly out of
// scope for the rollback-safety guard and must keep leaving a recoverable
// orphan payload behind, exactly as they did before it
// (docs/features/containerprofile-sqlite-backend.md). Only get()'s
// missing-file site prunes payloads, and only in the narrow case
// repairDeleteWithPayloads below documents.
func (s *StorageImpl) repairDelete(ctx context.Context, conn *sqlite.Conn, key string) error {
	return s.write(ctx, conn, priorityLow, holdPathRepair, resourceFromKey(key), false, func(_ context.Context, conn *sqlite.Conn) error {
		return DeleteMetadata(conn, key, nil)
	})
}

// repairDeleteWithPayloads prunes a superseded SQL payload before metadata.
// Only the missing-file branch calls it, after establishing rv IS NULL and
// no time-series marker. Corrupt-file repairs must preserve recovery bytes.
func (s *StorageImpl) repairDeleteWithPayloads(ctx context.Context, conn *sqlite.Conn, key string) error {
	return s.write(ctx, conn, priorityLow, holdPathRepair, resourceFromKey(key), false, func(_ context.Context, conn *sqlite.Conn) error {
		if err := DeletePayloads(conn, key); err != nil {
			return err
		}
		return DeleteMetadata(conn, key, nil)
	})
}

// migrateObject runs the external migration tool and unmarshals the output into objPtr.
// It is used by get() to migrate objects that need external migration.
// The caller must hold the write lock for key before calling this.
func (s *StorageImpl) migrateObject(ctx context.Context, conn *sqlite.Conn, path, key string, opts storage.GetOptions, objPtr runtime.Object) error {
	// Re-check if the file still needs migration — another goroutine may have
	// already migrated it while we were waiting for the write lock.
	payloadFileRetry, err := s.openPayloadFileWithFallback(makePayloadPath(path), os.O_RDONLY, 0)
	if err == nil {
		decoderRetry := gob.NewDecoder(NewDirectIOReader(payloadFileRetry))
		errRetry := decodeGobPayload(decoderRetry, objPtr)
		_ = payloadFileRetry.Close()
		if errRetry == nil {
			logger.L().Ctx(ctx).Info("Get - migration already completed by another thread", helpers.String("key", key))
			return nil
		}
	}

	typeName := "ContainerProfile"
	if _, ok := objPtr.(*softwarecomposition.SeccompProfile); ok {
		typeName = "SeccompProfile"
	}

	migrationCtx, migrationCancel := context.WithTimeout(ctx, 30*time.Second)
	defer migrationCancel()

	cmd := exec.CommandContext(migrationCtx, migrationBinaryPath, "-file", makePayloadPath(path), "-type", typeName)
	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		if errors.Is(migrationCtx.Err(), context.DeadlineExceeded) {
			logger.L().Ctx(ctx).Error("Get - migration tool timed out", helpers.String("key", key))
			return fmt.Errorf("migration tool timed out: %w", migrationCtx.Err())
		}
		// The caller left and the tool was killed. This says nothing about the
		// payload, so keep it for the next read.
		if errors.Is(migrationCtx.Err(), context.Canceled) {
			return fmt.Errorf("migration tool canceled: %w", migrationCtx.Err())
		}
		logger.L().Ctx(ctx).Error("Get - migration tool failed", helpers.Error(runErr), helpers.String("stderr", stderr.String()), helpers.String("key", key))
		// If migration tool fails, treat as corrupted and delete
		_ = s.repairDelete(ctx, conn, key)
		_ = s.appFs.Remove(makePayloadPath(path))
		if opts.IgnoreNotFound {
			return runtime.SetZeroValue(objPtr)
		} else {
			return storage.NewKeyNotFoundError(key, 0)
		}
	}

	// Migration tool outputted JSON, unmarshal it into objPtr
	fresh := reflect.New(reflect.TypeOf(objPtr).Elem()).Interface().(runtime.Object)
	if unmarshalErr := json.Unmarshal(out.Bytes(), fresh); unmarshalErr != nil {
		logger.L().Ctx(ctx).Error("Get - unmarshal migrated JSON failed", helpers.Error(unmarshalErr), helpers.String("key", key))
		return unmarshalErr
	}

	reflect.ValueOf(objPtr).Elem().Set(reflect.ValueOf(fresh).Elem())
	logger.L().Ctx(ctx).Info("Get - external migration successful", helpers.String("key", key))

	if _, saveErr := s.saveObject(ctx, conn, key, objPtr, nil, "", priorityLow, holdPathMigrate); saveErr != nil {
		logger.L().Ctx(ctx).Error("Get - failed to rewrite migrated object", helpers.Error(saveErr), helpers.String("key", key))
	} else {
		logger.L().Ctx(ctx).Info("Get - successfully migrated object to modern format", helpers.String("key", key))
	}

	return nil
}

// tryDecodePayload attempts to gob-decode the payload file at path into
// objPtr. It returns (true, nil) on a successful decode, (false, nil) if the
// file opened but is still undecodable, or (false, err) if the file could
// not even be opened -- err wraps afero.ErrFileNotFound when the file is
// simply gone (checkable via errors.Is), distinguishing "still needs
// migration" from "a concurrent Delete already removed it".
func (s *StorageImpl) tryDecodePayload(path string, objPtr runtime.Object) (bool, error) {
	f, err := s.openPayloadFileWithFallback(makePayloadPath(path), os.O_RDONLY, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	decoder := gob.NewDecoder(NewDirectIOReader(f))
	if decodeErr := decodeGobPayload(decoder, objPtr); decodeErr != nil {
		return false, nil
	}
	return true, nil
}

// migrationBinaryPath is the external migration tool invoked on every
// gob-migration path: execMigrationTool (get()'s hasReadLock/noLock states),
// migrateObject (hasWriteLock) and appendGobObjectFromFile (the list readers).
// Package-level var, not const, so tests can point it at a fixture script
// instead of the real /usr/bin/migration binary.
var migrationBinaryPath = "/usr/bin/migration"

// execMigrationTool runs the external migration binary against path and
// returns its JSON output on success. A timeout and a canceled caller are
// distinguished from any other tool failure via errors.Is(err,
// context.DeadlineExceeded) and errors.Is(err, context.Canceled) on the
// returned error, matching migrateObject's error-handling shape.
func execMigrationTool(ctx context.Context, path, typeName string) ([]byte, error) {
	migrationCtx, migrationCancel := context.WithTimeout(ctx, 30*time.Second)
	defer migrationCancel()

	cmd := exec.CommandContext(migrationCtx, migrationBinaryPath, "-file", makePayloadPath(path), "-type", typeName)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		if errors.Is(migrationCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("migration tool timed out: %w", migrationCtx.Err())
		}
		if errors.Is(migrationCtx.Err(), context.Canceled) {
			return nil, fmt.Errorf("migration tool canceled: %w", migrationCtx.Err())
		}
		return nil, fmt.Errorf("migration tool failed (stderr=%q): %w", stderr.String(), runErr)
	}
	return out.Bytes(), nil
}

// migrateObjectUnlocked implements RC3's fix for get()'s hasReadLock/noLock
// caller states (see .omc/plans/storage-locking-rewrite.md, Phase 1 step 3):
// it releases the write lock around the migration tool's up-to-30s exec,
// then re-acquires it and performs a three-way re-verify before committing,
// rather than holding the write lock for the whole exec as migrateObject
// does. This must NOT be used for the hasWriteLock caller state (reached
// from inside GuaranteedUpdate's read-modify-write transaction): dropping a
// lock that call didn't itself acquire would break that transaction's
// exclusivity, since StorageImpl has no resourceVersion conflict check to
// catch a concurrent write landing in the gap -- migrateObject stays
// unchanged and fully locked for that path.
//
// The three-way re-verify (N11) distinguishes: (a) the payload now decodes
// successfully -- a concurrent writer already handled it; objPtr holds that
// current, valid object, and neither the save nor delete branch fires; (b)
// the payload open fails specifically because the file no longer exists --
// a concurrent Delete won, so this aborts without resurrecting it (neither
// branch fires); (c) the file is present and still genuinely undecodable --
// commit the precomputed exec outcome (save on success, delete on
// migration-tool failure, plain error on timeout or cancellation), exactly
// as migrateObject does today.
//
// The caller must hold the write lock for key before calling this. It is
// guaranteed to still hold the write lock when this returns, by any path --
// the internal unlock/exec/relock is transparent to the caller. Re-acquiring
// the lock after the exec uses a context detached from ctx's cancellation
// (context.WithoutCancel) so a caller-context cancellation during the
// (bounded, 30s) exec cannot leave this function returning without the lock
// its caller's own unlock logic expects -- this mirrors an already-accepted
// residual elsewhere in this file (get()'s own migration-upgrade lock
// acquisitions use the caller's context with no lockTimeout child either).
func (s *StorageImpl) migrateObjectUnlocked(ctx context.Context, conn *sqlite.Conn, path, key string, opts storage.GetOptions, objPtr runtime.Object) error {
	// Fast path, still locked: another goroutine may have already migrated
	// the object while we were waiting for the write lock.
	if decoded, decodeErr := s.tryDecodePayload(path, objPtr); decodeErr == nil && decoded {
		logger.L().Ctx(ctx).Info("Get - migration already completed by another thread", helpers.String("key", key))
		return nil
	}

	typeName := "ContainerProfile"
	if _, ok := objPtr.(*softwarecomposition.SeccompProfile); ok {
		typeName = "SeccompProfile"
	}

	s.locks.Unlock(key)
	migratedJSON, execErr := execMigrationTool(ctx, path, typeName)
	// Re-acquire no matter what: this function is guaranteed to still hold
	// the write lock on return (see the doc comment above), and callers
	// unlock unconditionally right after it returns without checking for an
	// error -- MapMutex.Unlock doesn't verify ownership, so returning here
	// without the lock would have the caller release a lock it never
	// reacquired, corrupting lock state for this key (or, if another
	// goroutine has since legitimately acquired it, releasing *their* lock).
	// relockCtx (context.WithoutCancel) already implies "keep trying rather
	// than give up": today Lock genuinely cannot fail for it (its only error
	// paths require either a nil ctx, which this never is, or the ctx's own
	// cancellation, which a detached context never observes), but loop
	// instead of relying on that, so the guarantee holds even if Lock's
	// error semantics change later.
	relockCtx := context.WithoutCancel(ctx)
	for {
		if lockErr := s.locks.Lock(relockCtx, key); lockErr == nil {
			break
		} else {
			logger.L().Ctx(ctx).Error("Get - failed to re-acquire write lock after migration exec, retrying", helpers.Error(lockErr), helpers.String("key", key))
		}
	}

	reDecoded, reErr := s.tryDecodePayload(path, objPtr)
	switch {
	case reErr == nil && reDecoded:
		// (a) a concurrent writer already fixed it; objPtr now holds the
		// current, valid object.
		return nil
	case errors.Is(reErr, afero.ErrFileNotFound):
		// (b) a concurrent Delete won while we were unlocked; abort without
		// resurrecting it.
		if opts.IgnoreNotFound {
			return runtime.SetZeroValue(objPtr)
		}
		return storage.NewKeyNotFoundError(key, 0)
	default:
		// (c) still genuinely undecodable; commit the precomputed outcome.
		if execErr != nil {
			if errors.Is(execErr, context.DeadlineExceeded) {
				logger.L().Ctx(ctx).Error("Get - migration tool timed out", helpers.String("key", key))
				return execErr
			}
			// The caller left and the tool was killed. This says nothing about
			// the payload, so keep it for the next read.
			if errors.Is(execErr, context.Canceled) {
				return execErr
			}
			logger.L().Ctx(ctx).Error("Get - migration tool failed", helpers.Error(execErr), helpers.String("key", key))
			_ = s.repairDelete(ctx, conn, key)
			_ = s.appFs.Remove(makePayloadPath(path))
			if opts.IgnoreNotFound {
				return runtime.SetZeroValue(objPtr)
			}
			return storage.NewKeyNotFoundError(key, 0)
		}
		fresh := reflect.New(reflect.TypeOf(objPtr).Elem()).Interface().(runtime.Object)
		if unmarshalErr := json.Unmarshal(migratedJSON, fresh); unmarshalErr != nil {
			logger.L().Ctx(ctx).Error("Get - unmarshal migrated JSON failed", helpers.Error(unmarshalErr), helpers.String("key", key))
			return unmarshalErr
		}
		reflect.ValueOf(objPtr).Elem().Set(reflect.ValueOf(fresh).Elem())
		logger.L().Ctx(ctx).Info("Get - external migration successful", helpers.String("key", key))
		if _, saveErr := s.saveObject(ctx, conn, key, objPtr, nil, "", priorityLow, holdPathMigrate); saveErr != nil {
			logger.L().Ctx(ctx).Error("Get - failed to rewrite migrated object", helpers.Error(saveErr), helpers.String("key", key))
		} else {
			logger.L().Ctx(ctx).Info("Get - successfully migrated object to modern format", helpers.String("key", key))
		}
		return nil
	}
}

// GetList unmarshalls objects found at key into a *List api object (an object
// that satisfies runtime.IsList definition).
// If 'opts.Recursive' is false, 'key' is used as an exact match. If `opts.Recursive`
// is true, 'key' is used as a prefix.
// The returned contents may be delayed, but it is guaranteed that they will
// match 'opts.ResourceVersion' according 'opts.ResourceVersionMatch'.
// GetList only returns metadata for the objects, not the objects themselves.
//
// GetList acquires and releases a pool connection separately for each internal
// SQLite-level page of results, rather than holding one connection for the whole
// call: the ResourceVersionFullSpec branch takes a per-key read lock per object,
// and a connection held idle while stalled on one of those locks would otherwise
// stay pinned through every subsequent page too. Callers that already hold their
// own connection and want the whole list in one call should use GetListWithConn
// instead, which keeps that single connection for its entire duration.
func (s *StorageImpl) GetList(ctx context.Context, key string, opts storage.ListOptions, listObj runtime.Object) error {
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.GetList")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()

	ctx, predicate, v, elem, limit, batchSize, cursor, isFullSpec, err := s.prepareGetList(ctx, key, opts, listObj)
	if err != nil {
		return err
	}

	pageLast := ""
	for limit == 0 || int64(v.Len()) < limit {
		// Mirrors genericrest.Store.DeleteCollection's own between-pages
		// ctx.Done() check: without this, an unlimited (or large-limit) list
		// spanning many internal pages has nothing but poolContext()'s own
		// fixed timeout (derived from context.Background(), not the caller's
		// ctx) to bound it -- a cancelled caller ctx would otherwise go
		// unnoticed until the whole result is assembled.
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		remaining := nextPageSize(limit, batchSize, int64(v.Len()))

		beforePool := time.Now()
		poolCtx, cancel := poolContext()
		conn, err := s.pool.Take(poolCtx)
		if err != nil {
			cancel()
			metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))
			return newContentionTimeoutError("list", key, err)
		}
		metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))
		fetched, err := s.fetchListPage(ctx, conn, key, cursor, remaining, isFullSpec, predicate, v, elem)
		if err == nil {
			fetched.pageLast, err = continueIfMore(conn, key, limit, int64(v.Len()), remaining, fetched)
		}
		s.pool.Put(conn)
		cancel()
		if err != nil {
			return err
		}
		pageLast = fetched.pageLast

		if int64(fetched.count) < remaining {
			pageLast = ""
			break
		}
		cursor = pageLast
	}

	return setListContinue(listObj, pageLast)
}

// GetListWithConn is the same as GetList, but reuses a single, caller-supplied
// connection for the entire (possibly multi-page) call, instead of acquiring and
// releasing a connection separately per internal page. Use this only when the
// caller already holds its own connection for other reasons; it pins that
// connection across any per-key lock waits that occur along the way.
func (s *StorageImpl) GetListWithConn(ctx context.Context, conn *sqlite.Conn, key string, opts storage.ListOptions, listObj runtime.Object) error {
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.GetList")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()

	ctx, predicate, v, elem, limit, batchSize, cursor, isFullSpec, err := s.prepareGetList(ctx, key, opts, listObj)
	if err != nil {
		return err
	}

	pageLast := ""
	for limit == 0 || int64(v.Len()) < limit {
		// See the matching check in GetList.
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		remaining := nextPageSize(limit, batchSize, int64(v.Len()))

		fetched, err := s.fetchListPage(ctx, conn, key, cursor, remaining, isFullSpec, predicate, v, elem)
		if err == nil {
			fetched.pageLast, err = continueIfMore(conn, key, limit, int64(v.Len()), remaining, fetched)
		}
		if err != nil {
			return err
		}
		pageLast = fetched.pageLast

		if int64(fetched.count) < remaining {
			pageLast = ""
			break
		}
		cursor = pageLast
	}

	return setListContinue(listObj, pageLast)
}

// defaultListBatchSize bounds how many entries GetList/GetListWithConn fetch
// from SQLite per internal round trip. It is an internal chunking detail only
// -- it does not cap how many items a List call can return. A caller that
// doesn't set Predicate.Limit (limit == 0, "no pagination requested") gets
// every matching item, fetched in batches of this size and reassembled across
// as many internal pages as needed; a caller that does set Limit gets exactly
// that many (or fewer, with a continue token), matching Kubernetes List API
// conventions: Limit == 0 means "no limit," not "default to some limit."
//
// A negative Limit is not a valid "no limit" request -- it is preserved as an
// invalid/degenerate input and, like the pre-fix code, results in an empty
// list (the loop's `limit == 0 || v.Len() < limit` guard is false for both
// v.Len()==0 and any negative limit, so the loop body never runs), rather
// than being silently reinterpreted as "unlimited."
const defaultListBatchSize = 500

// nextPageSize returns how many entries the next internal SQLite page should
// request. For an unlimited list (limit == 0) this is always batchSize. For a
// limited list it's however many more items are needed to reach limit,
// clamped to batchSize so a single client-requested large limit still fetches
// (and releases its pool connection) in bounded chunks. A negative limit
// returns 0 directly -- GetList/GetListWithConn's own loop guard already
// never enters the loop body for one, but this makes the "negative limit
// asks for nothing" contract hold on its own terms rather than depending on
// how that loop condition happens to be phrased.
//
// Accepted minor inefficiency: for an unlimited list whose total item count
// is an exact multiple of batchSize, the loop always takes one extra,
// zero-row internal round trip (pool acquire/fetch/release) before it can
// tell the data is exhausted -- always requesting a full batchSize means
// there's no cheaper way to distinguish "exactly batchSize items left" from
// "more than batchSize items left" without a second signal (e.g. requesting
// batchSize+1 and trimming). Harmless for correctness, and not worth the
// added complexity for a boundary-only case.
func nextPageSize(limit, batchSize, fetched int64) int64 {
	if limit < 0 {
		return 0
	}
	if limit == 0 {
		return batchSize
	}
	remaining := limit - fetched
	if remaining > batchSize {
		return batchSize
	}
	return remaining
}

// prepareGetList performs the (connection-independent) setup shared by GetList
// and GetListWithConn: predicate normalization and pulling the destination slice,
// element type, page limit, starting cursor and full-spec flag out of listObj/opts.
// It returns the normalized predicate for the caller to reuse across pages -- opts
// is passed by value, so mutating opts.Predicate here does not propagate back to
// the caller's own copy.
//
// limit is the caller's requested total item count: exactly 0 means the
// caller did not request pagination, so GetList/GetListWithConn must return
// every matching item rather than silently truncating. A negative limit is
// left as-is (not normalized to 0 or treated as unlimited) so the loop guard
// in GetList/GetListWithConn preserves the pre-fix behavior of returning an
// empty list for that degenerate input. batchSize is purely the internal
// per-round-trip fetch size (see defaultListBatchSize) and never caps the
// total result on its own.
func (s *StorageImpl) prepareGetList(ctx context.Context, key string, opts storage.ListOptions, listObj runtime.Object) (_ context.Context, predicate storage.SelectionPredicate, v reflect.Value, elem reflect.Type, limit int64, batchSize int64, cursor string, isFullSpec bool, err error) {
	predicate, err = normalizeSelectionPredicate(opts.Predicate)
	if err != nil {
		logger.L().Ctx(ctx).Error("GetList - normalize selection predicate failed", helpers.Error(err))
		return ctx, predicate, v, elem, 0, 0, "", false, err
	}
	if err := validateContinue(predicate.Continue); err != nil {
		return ctx, predicate, v, elem, 0, 0, "", false, err
	}
	opts.Predicate = predicate

	listPtr, err := meta.GetItemsPtr(listObj)
	if err != nil {
		logger.L().Ctx(ctx).Error("GetList - get items ptr failed", helpers.Error(err), helpers.String("key", key))
		return ctx, predicate, v, elem, 0, 0, "", false, err
	}
	v, err = conversion.EnforcePtr(listPtr)
	if err != nil || v.Kind() != reflect.Slice {
		logger.L().Ctx(ctx).Error("GetList - need ptr to slice", helpers.Error(err), helpers.String("key", key))
		return ctx, predicate, v, elem, 0, 0, "", false, fmt.Errorf("need ptr to slice: %v", err)
	}
	// limit == 0 means the caller did not request pagination -- do not
	// substitute a default that would silently truncate the result. Only the
	// internal per-round-trip batch size defaults to a fixed value. A
	// negative limit is passed through unchanged (see the doc comment above).
	limit = opts.Predicate.Limit
	batchSize = defaultListBatchSize
	// populate list object
	elem = v.Type().Elem()
	v.Set(reflect.MakeSlice(v.Type(), 0, 0))
	isFullSpec = opts.ResourceVersion == softwarecomposition.ResourceVersionFullSpec

	return ctx, predicate, v, elem, limit, batchSize, opts.Predicate.Continue, isFullSpec, nil
}

// validateContinue refuses a continue token storage did not hand out. A token
// is the rowid of the last object of the previous page, and the list queries
// compare it with rowid. SQLite compares any other text with an integer
// without an error (text sorts after every number), so a token that is not a
// number returned an empty page, as if the list had ended, and a negative one
// started over from the first object. kube-apiserver's etcd store answers an
// invalid token with 400 Bad Request; so does storage.
func validateContinue(cont string) error {
	if cont == "" {
		return nil
	}
	if rowid, err := strconv.ParseInt(cont, 10, 64); err != nil || rowid < 0 {
		return apierrors.NewBadRequest("invalid continue token: use the continue value of the previous page")
	}
	return nil
}

// listPageResult is the outcome of fetching one internal SQLite-level page.
type listPageResult struct {
	pageLast string
	count    int // raw entries fetched from SQLite, before predicate filtering
}

// fetchListPage fetches one internal page (up to `remaining` entries from SQLite
// starting at cursor) and appends predicate-matching objects to v. The returned
// count is how many raw entries were fetched (as opposed to how many matched and
// were appended) -- the caller uses it to decide whether more entries might still
// exist upstream.
func (s *StorageImpl) fetchListPage(ctx context.Context, conn *sqlite.Conn, key string, cursor string, remaining int64, isFullSpec bool, predicate storage.SelectionPredicate, v reflect.Value, elem reflect.Type) (listPageResult, error) {
	var entries []string
	var pageLast string
	var err error
	if isFullSpec {
		if err := s.refuseForeign("list", key); err != nil {
			return listPageResult{}, err
		}
		// get names from SQLite
		entries, pageLast, err = listMetadataKeys(conn, key, cursor, remaining)
	} else {
		// get metadata from SQLite
		entries, pageLast, err = listMetadata(conn, key, cursor, remaining)
	}
	if err != nil {
		return listPageResult{}, fmt.Errorf("list objects for %q: %w", key, err)
	}

	v.Grow(len(entries))

	for _, entry := range entries {
		obj := reflect.New(elem).Interface().(runtime.Object)
		if isFullSpec {
			if err := s.get(ctx, conn, entry, storage.GetOptions{}, obj, noLock); err != nil {
				logger.L().Ctx(ctx).Error("GetList - get object failed", helpers.Error(err), helpers.String("key", entry))
				continue
			}
		} else {
			if err := json.Unmarshal([]byte(entry), obj); err != nil {
				logger.L().Ctx(ctx).Error("GetList - unmarshal metadata failed", helpers.Error(err), helpers.String("key", key))
				continue
			}
		}

		matched, err := predicate.Matches(obj)
		if err != nil {
			return listPageResult{}, fmt.Errorf("match selection predicate: %w", err)
		}
		if matched {
			v.Set(reflect.Append(v, reflect.ValueOf(obj).Elem()))
		}
	}

	return listPageResult{pageLast: pageLast, count: len(entries)}, nil
}

// continueIfMore returns the continue token for a page that just filled the
// caller's limit: fetched.pageLast when more rows are stored after it, "" when
// the page holds the last one. Without this check a page that fills limit
// exactly hands out a token whose next page is empty. Any other page keeps
// fetched.pageLast: GetList either reads on, or stops at a short page and drops
// the token itself. It runs on the connection that fetched the page.
//
// Like the etcd3 store, it looks at stored rows, not at the predicate: when the
// rows left all fail a label or field selector, the token stays and the next
// page is empty.
func continueIfMore(conn *sqlite.Conn, key string, limit, listed, remaining int64, fetched listPageResult) (string, error) {
	if limit <= 0 || listed < limit || int64(fetched.count) < remaining || fetched.pageLast == "" {
		return fetched.pageLast, nil
	}
	more, err := hasMetadataAfter(conn, key, fetched.pageLast)
	if err != nil {
		return "", fmt.Errorf("list objects for %q: %w", key, err)
	}
	if !more {
		return "", nil
	}
	return fetched.pageLast, nil
}

// setListMeta sets listObj's continue token and ensures listObj has a non-empty
// resourceVersion, satisfying client-go's RetryWatcher (issue #419).
func setListMeta(listObj runtime.Object, pageLast string) error {
	listAccessor, err := meta.ListAccessor(listObj)
	if err != nil {
		return fmt.Errorf("list accessor: %w", err)
	}
	if pageLast != "" {
		listAccessor.SetContinue(pageLast)
	}
	listAccessor.SetResourceVersion(computeListResourceVersion(listObj))
	return nil
}

// setListContinue sets listObj's continue token and resourceVersion.
func setListContinue(listObj runtime.Object, pageLast string) error {
	return setListMeta(listObj, pageLast)
}

// computeListResourceVersion returns the maximum resourceVersion among the
// items in listObj, or "1" if the list is empty or has no numeric resourceVersion.
// This guarantees list responses return a valid non-empty, non-zero resourceVersion
// required by client-go RetryWatcher (issue #419).
func computeListResourceVersion(listObj runtime.Object) string {
	items, err := meta.ExtractList(listObj)
	if err != nil || len(items) == 0 {
		return "1"
	}
	var maxRV uint64
	for _, item := range items {
		if acc, err := meta.Accessor(item); err == nil {
			if rvStr := acc.GetResourceVersion(); rvStr != "" {
				if rv, err := strconv.ParseUint(rvStr, 10, 64); err == nil && rv > maxRV {
					maxRV = rv
				}
			}
		}
	}
	if maxRV > 0 {
		return strconv.FormatUint(maxRV, 10)
	}
	return "1"
}

// getListWithSpec is the same as GetList, but it returns the full objects instead of just the metadata.
func (s *StorageImpl) getListWithSpec(ctx context.Context, key string, _ storage.ListOptions, listObj runtime.Object) error {
	if err := s.refuseForeign("list", key); err != nil {
		return err
	}
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.getListWithSpec")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	listPtr, err := meta.GetItemsPtr(listObj)
	if err != nil {
		logger.L().Ctx(ctx).Error("getListWithSpec - get items ptr failed", helpers.Error(err), helpers.String("key", key))
		return err
	}
	v, err := conversion.EnforcePtr(listPtr)
	if err != nil || v.Kind() != reflect.Slice {
		logger.L().Ctx(ctx).Error("getListWithSpec - need ptr to slice", helpers.Error(err), helpers.String("key", key))
		return fmt.Errorf("need ptr to slice: %v", err)
	}

	p := filepath.Join(s.root, key)
	var payloadFiles []string

	payloadPath := makePayloadPath(p)
	if exists, _ := afero.Exists(s.appFs, payloadPath); exists {
		// key refers to one object
		payloadFiles = append(payloadFiles, payloadPath)
	} else {
		_ = afero.Walk(s.appFs, p, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() && IsPayloadFile(path) {
				payloadFiles = append(payloadFiles, path)
			}
			return nil
		})
	}
	for _, payloadFile := range payloadFiles {
		if err := s.appendGobObjectFromFile(ctx, payloadFile, v); err != nil {
			logger.L().Ctx(ctx).Error("getListWithSpec - appending Gob object from file failed", helpers.Error(err), helpers.String("path", payloadFile))
		}
	}
	return setListMeta(listObj, "")
}

func (s *StorageImpl) getStateFromObject(ctx context.Context, obj runtime.Object) (*objState, error) {
	state := &objState{
		obj:  obj,
		meta: &storage.ResponseMeta{},
	}

	rv, err := s.versioner.ObjectResourceVersion(obj)
	if err != nil {
		logger.L().Ctx(ctx).Error("getStateFromObject - get object resource version failed", helpers.Error(err), helpers.Interface("object", obj))
		return nil, fmt.Errorf("couldn't get resource version: %v", err)
	}
	state.rev = int64(rv)
	state.meta.ResourceVersion = uint64(state.rev)

	state.data, err = json.Marshal(obj)
	if err != nil {
		logger.L().Ctx(ctx).Error("getStateFromObject - marshal object failed", helpers.Error(err), helpers.Interface("object", obj))
		return nil, err
	}
	if err := s.versioner.UpdateObject(state.obj, rv); err != nil {
		logger.L().Ctx(ctx).Error("getStateFromObject - update object version failed", helpers.Error(err), helpers.Interface("object", obj))
	}
	return state, nil
}

// GuaranteedUpdate keeps calling 'tryUpdate()' to update key 'key' (of type 'destination')
// retrying the update until success if there is index conflict.
// Note that object passed to tryUpdate may change across invocations of tryUpdate() if
// other writers are simultaneously updating it, so tryUpdate() needs to take into account
// the current contents of the object when deciding how the update object should look.
// If the key doesn't exist, it will return NotFound storage error if ignoreNotFound=false
// else `destination` will be set to the zero value of its type.
// If the eventual successful invocation of `tryUpdate` returns an output with the same serialized
// contents as the input, it won't perform any update, but instead set `destination` to an object with those
// contents.
// If 'cachedExistingObject' is non-nil, it can be used as a suggestion about the
// current version of the object to avoid read operation from storage to get it.
// However, the implementations have to retry in case suggestion is stale.
//
// Example:
//
// s := /* implementation of Interface */
// err := s.GuaranteedUpdate(
//
//	 "myKey", &MyType{}, true, preconditions,
//	 func(input runtime.Object, res ResponseMeta) (runtime.Object, *uint64, error) {
//	   // Before each invocation of the user defined function, "input" is reset to
//	   // current contents for "myKey" in database.
//	   curr := input.(*MyType)  // Guaranteed to succeed.
//
//	   // Make the modification
//	   curr.Counter++
//
//	   // Return the modified object - return an error to stop iterating. Return
//	   // a uint64 to alter the TTL on the object, or nil to keep it the same value.
//	   return cur, nil, nil
//	}, cachedExistingObject
//
// )
func (s *StorageImpl) GuaranteedUpdate(
	ctx context.Context, key string, metaOut runtime.Object, ignoreNotFound bool,
	preconditions *storage.Preconditions, tryUpdate storage.UpdateFunc, cachedExistingObject runtime.Object) error {
	if singleWriterEnabled {
		return s.guaranteedUpdateSingleWriter(ctx, key, metaOut, ignoreNotFound, preconditions, tryUpdate, cachedExistingObject, "", priorityHigh)
	}
	if s.gate != nil {
		if err := s.refuseForeign("update", key); err != nil {
			return err
		}
		return ErrGateRequiresSingleWriter
	}
	poolCtx, cancel := poolContext()
	defer cancel()
	beforePool := time.Now()
	conn, err := s.pool.Take(poolCtx)
	if err != nil {
		metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))
		return newContentionTimeoutError("update", key, err)
	}
	metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))
	defer s.pool.Put(conn)
	return s.GuaranteedUpdateWithConn(ctx, conn, key, metaOut, ignoreNotFound, preconditions, tryUpdate, cachedExistingObject, "")
}

func (s *StorageImpl) GuaranteedUpdateWithConn(
	ctx context.Context, conn *sqlite.Conn, key string, metaOut runtime.Object, ignoreNotFound bool,
	preconditions *storage.Preconditions, tryUpdate storage.UpdateFunc, cachedExistingObject runtime.Object, checksum string) error {
	if err := s.refuseForeign("update", key); err != nil {
		return err
	}
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.GuaranteedUpdate")
	span.SetAttributes(attribute.String("key", key))
	defer span.End()
	// add conn to context now (rather than only once tryUpdate has succeeded,
	// as before): the "before" snapshot's PreSave call (below, taken ahead of
	// tryUpdate) needs the same conn-bearing context that the "after" (ret)
	// PreSave call gets, or a processor that reads the connection out of ctx
	// (e.g. ContainerProfileProcessor.PreSave) panics on the orig snapshot.
	ctx = context.WithValue(ctx, connKey, conn)
	_, spanLock := otel.Tracer("").Start(ctx, "waiting for lock")
	beforeLock := time.Now()
	lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
	defer lockCancel()
	err := s.locks.Lock(lockCtx, key)
	spanLock.End()
	lockDuration := time.Since(beforeLock)
	if err != nil {
		metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeTimeout, lockDuration)
		logger.L().Debug("GuaranteedUpdate - lock failed", helpers.Error(err), helpers.String("key", key))
		return newContentionTimeoutError("update", key, err)
	}
	metrics.ObserveLockWait(resourceFromKey(key), metrics.OutcomeAcquired, lockDuration)
	defer s.locks.Unlock(key)
	if lockDuration > time.Second {
		logger.L().Debug("GuaranteedUpdate/", helpers.String("key", key), helpers.String("lockDuration", lockDuration.String()))
	}

	// key preparation is skipped
	// otel span tracking is skipped

	v, err := conversion.EnforcePtr(metaOut)
	if err != nil {
		logger.L().Ctx(ctx).Error("GuaranteedUpdate - unable to convert output object to pointer", helpers.Error(err), helpers.String("key", key))
		return fmt.Errorf("unable to convert output object to pointer: %v", err)
	}

	getCurrentState := func() (*objState, error) {
		objPtr := reflect.New(v.Type()).Interface().(runtime.Object)
		err := s.get(ctx, conn, key, storage.GetOptions{IgnoreNotFound: ignoreNotFound}, objPtr, hasWriteLock)
		if err != nil {
			logger.L().Ctx(ctx).Error("GuaranteedUpdate - get failed", helpers.Error(err), helpers.String("key", key))
			return nil, err
		}
		return s.getStateFromObject(ctx, objPtr)
	}

	var origState *objState
	var origStateIsCurrent bool
	if cachedExistingObject != nil {
		origState, err = s.getStateFromObject(ctx, cachedExistingObject)
	} else {
		origState, err = getCurrentState()
		origStateIsCurrent = true
	}
	if err != nil {
		logger.L().Ctx(ctx).Error("GuaranteedUpdate - get original state failed", helpers.Error(err), helpers.String("key", key))
		return err
	}

	// check object size
	annotations := origState.obj.(metav1.Object).GetAnnotations()
	if annotations != nil && annotations[helpersv1.StatusMetadataKey] == helpersv1.TooLarge {
		logger.L().Debug("GuaranteedUpdate - already too large object, skipping update", helpers.String("key", key))
		// no change, return the original object
		v.Set(reflect.ValueOf(origState.obj).Elem())
		return nil
	}

	for {
		// run preconditions
		if err := preconditions.Check(key, origState.obj); err != nil {
			// If our data is already up-to-date, return the error
			if origStateIsCurrent {
				logger.L().Ctx(ctx).Error("GuaranteedUpdate - preconditions check failed", helpers.Error(err), helpers.String("key", key))
				return err
			}

			// It's possible we were working with stale data
			// Actually fetch
			origState, err = getCurrentState()
			if err != nil {
				logger.L().Ctx(ctx).Error("GuaranteedUpdate - get state failed", helpers.Error(err), helpers.String("key", key))
				return err
			}
			origStateIsCurrent = true
			// Retry
			continue
		}

		// Snapshot the "before" state now, before tryUpdate runs. tryUpdate may
		// mutate origState.obj in place and return that same reference (this is
		// exactly what genericregistry.Store's own finalizer-delete tryUpdate
		// does, via markAsDeleting) -- capturing this snapshot after tryUpdate
		// ran would observe the already-mutated state, making the no-op-update
		// check below spuriously always-equal and silently dropping the write.
		orig := origState.obj.DeepCopyObject() // FIXME this is expensive
		_ = s.processor.PreSave(ctx, orig)

		// run tryUpdate
		ret, _, err := tryUpdate(origState.obj, storage.ResponseMeta{})
		if err != nil {
			// If our data is already up-to-date, return the error
			if origStateIsCurrent {
				if !apierrors.IsNotFound(err) && !apierrors.IsInvalid(err) {
					logger.L().Ctx(ctx).Error("GuaranteedUpdate - tryUpdate func failed", helpers.Error(err), helpers.String("key", key))
				}
				logger.L().Debug("GuaranteedUpdate - tryUpdate func failed", helpers.Error(err), helpers.String("key", key))
				return err
			}

			// It's possible we were working with stale data
			// Remember the revision of the potentially stale data and the resulting update error
			cachedRev := origState.rev
			cachedUpdateErr := err

			// Actually fetch
			origState, err = getCurrentState()
			if err != nil {
				logger.L().Ctx(ctx).Error("GuaranteedUpdate - get state failed", helpers.Error(err), helpers.String("key", key))
				return err
			}
			origStateIsCurrent = true

			// it turns out our cached data was not stale, return the error
			if cachedRev == origState.rev {
				if !apierrors.IsNotFound(err) && !apierrors.IsInvalid(err) {
					logger.L().Ctx(ctx).Error("GuaranteedUpdate - tryUpdate func failed", helpers.Error(err), helpers.String("key", key))
				}
				logger.L().Debug("GuaranteedUpdate - tryUpdate func failed", helpers.Error(err), helpers.String("key", key))
				return cachedUpdateErr
			}

			// Retry
			continue
		}

		// call processor on object to be saved
		if err := s.processor.PreSave(ctx, ret); err != nil {
			if errors.Is(err, ObjectTooLargeError) {
				// clear spec to not bloat the storage
				clearSpec(ret)
				// update annotations with the new state
				metadata := ret.(metav1.Object)
				annotations := metadata.GetAnnotations()
				if annotations == nil {
					annotations = make(map[string]string)
				}
				annotations[helpersv1.StatusMetadataKey] = helpersv1.TooLarge
				metadata.SetAnnotations(annotations)
				logger.L().Debug("GuaranteedUpdate - too large object, skipping update", helpers.String("key", key))
				// we don't return here as we still need to save the object with updated annotations
			} else {
				logger.L().Debug("GuaranteedUpdate - processor.PreSave failed", helpers.Error(err), helpers.String("key", key))
				return err
			}
		}

		// check if the object is the same as the original
		if sameStoredContent(orig, ret) {
			logger.L().Debug("GuaranteedUpdate - tryUpdate returned the same object, no update needed", helpers.String("key", key))
			// no change, return the original object
			v.Set(reflect.ValueOf(origState.obj).Elem())
			return nil
		}

		// save to disk and fill into metaOut
		metaEvent, err := s.saveObject(ctx, conn, key, ret, metaOut, checksum, priorityHigh, holdPathLegacyCommit)
		if err != nil {
			logger.L().Ctx(ctx).Error("GuaranteedUpdate - save object failed", helpers.Error(err), helpers.String("key", key))
			return err
		}
		// Only successful updates should produce modification events
		s.watchDispatcher.Modified(key, metaEvent, ret)
		return nil
	}
}

// Count returns number of different entries under the key (generally being path prefix).
func (s *StorageImpl) Count(key string) (int64, error) {
	logger.L().Debug("Custom storage count", helpers.String("key", key))
	poolCtx, cancel := poolContext()
	defer cancel()
	beforePool := time.Now()
	conn, err := s.pool.Take(poolCtx)
	if err != nil {
		metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))
		return 0, newContentionTimeoutError("count", key, err)
	}
	metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))
	defer s.pool.Put(conn)
	return countMetadata(conn, key)
}

// RequestWatchProgress fulfills the storage.Interface
//
// Its function is only relevant to etcd.
func (s *StorageImpl) RequestWatchProgress(context.Context) error {
	return nil
}

// GetByNamespace returns all objects in a given namespace, given their api version and kind.
func (s *StorageImpl) GetByNamespace(ctx context.Context, apiVersion, kind, namespace string, listObj runtime.Object) error {
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.GetByNamespace")
	span.SetAttributes(attribute.String("apiVersion", apiVersion), attribute.String("kind", kind), attribute.String("namespace", namespace))
	defer span.End()

	p := filepath.Join(apiVersion, kind, namespace)

	return s.getListWithSpec(ctx, p, storage.ListOptions{}, listObj)
}

// GetByCluster returns all objects in a given cluster, given their api version and kind.
func (s *StorageImpl) GetByCluster(ctx context.Context, apiVersion, kind string, listObj runtime.Object) error {
	ctx, span := otel.Tracer("").Start(ctx, "StorageImpl.GetClusterScopedResource")
	defer span.End()

	p := filepath.Join(apiVersion, kind)

	return s.getListWithSpec(ctx, p, storage.ListOptions{}, listObj)
}

// appendGobObjectFromFile unmarshalls a Gob file into a runtime.Object and appends it to the underlying list object.
// restoreReadLock re-takes the read lock a migration dropped. The caller's deferred RUnlock
// runs whatever happens, so this acquire must not fail on a request context that is already
// done: an RUnlock without its acquire leaves the key's reader count at -1, which no later
// Lock can pass, or dereferences a state that was evicted in between. The cancellation is
// removed the way GuaranteedUpdate's relockCtx removes it, and the wait stays bounded by
// the writer that holds the key.
func (s *StorageImpl) restoreReadLock(ctx context.Context, key string) {
	if err := s.locks.RLock(context.WithoutCancel(ctx), key); err != nil {
		logger.L().Ctx(ctx).Error("failed to restore read lock", helpers.Error(err), helpers.String("key", key))
	}
}

func (s *StorageImpl) appendGobObjectFromFile(ctx context.Context, path string, v reflect.Value) error {
	key := s.keyFromPath(path)
	if err := s.refuseForeign("list", key); err != nil {
		return err
	}
	lockCtx, lockCancel := context.WithTimeout(ctx, lockTimeout)
	defer lockCancel()
	err := s.locks.RLock(lockCtx, key)
	if err != nil {
		return newContentionTimeoutError("list", key, err)
	}
	defer s.locks.RUnlock(key)
	payloadFile, err := s.openPayloadFileWithFallback(path, os.O_RDONLY, 0)
	if err != nil {
		// skip if file is not readable, maybe it was deleted
		return nil
	}
	defer func() {
		_ = payloadFile.Close()
	}()

	obj := reflect.New(v.Type().Elem()).Interface().(runtime.Object)

	// Try normal decode first
	decoder := gob.NewDecoder(NewDirectIOReader(payloadFile))
	err = decodeGobPayload(decoder, obj)
	if err != nil {
		// If it fails with type error, try legacy decoding via external tool
		if strings.Contains(err.Error(), "gob: wrong type") || strings.Contains(err.Error(), "extra fields") {
			logger.L().Ctx(ctx).Info("appendGobObjectFromFile - detected gob type mismatch, attempting external migration", helpers.Error(err), helpers.String("path", path))

			// Rewrite the object in the modern format to complete the migration
			// We upgrade to a write lock BEFORE running the migration tool to prevent concurrent migration attempts
			s.locks.RUnlock(key)
			// re-acquire read lock if anything fails or when we are done
			defer s.restoreReadLock(ctx, key)

			if lockErr := s.locks.Lock(ctx, key); lockErr != nil {
				logger.L().Ctx(ctx).Error("appendGobObjectFromFile - failed to acquire write lock for migration", helpers.Error(lockErr), helpers.String("path", path))
				return fmt.Errorf("failed to acquire write lock for migration: %w", lockErr)
			}
			defer s.locks.Unlock(key)

			// Re-check if the file still needs migration now that we have the write lock
			// Another thread might have finished the migration while we were waiting for the lock
			payloadFileRetry, err := s.openPayloadFileWithFallback(path, os.O_RDONLY, 0)
			if err == nil {
				decoderRetry := gob.NewDecoder(NewDirectIOReader(payloadFileRetry))
				errRetry := decodeGobPayload(decoderRetry, obj)
				_ = payloadFileRetry.Close()
				if errRetry == nil {
					logger.L().Ctx(ctx).Info("appendGobObjectFromFile - migration already completed by another thread", helpers.String("path", path))
					v.Set(reflect.Append(v, reflect.ValueOf(obj).Elem()))
					return nil
				}
			}

			typeName := "ContainerProfile"
			if _, ok := obj.(*softwarecomposition.SeccompProfile); ok {
				typeName = "SeccompProfile"
			}

			// Run migration tool: /usr/bin/migration -file <path> -type <typeName>
			migrationCtx, migrationCancel := context.WithTimeout(ctx, 30*time.Second)
			defer migrationCancel()

			cmd := exec.CommandContext(migrationCtx, migrationBinaryPath, "-file", path, "-type", typeName)
			var out bytes.Buffer
			var stderr bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &stderr
			if runErr := cmd.Run(); runErr != nil {
				if errors.Is(migrationCtx.Err(), context.DeadlineExceeded) {
					logger.L().Ctx(ctx).Error("appendGobObjectFromFile - migration tool timed out", helpers.String("path", path))
					return nil // treat as skip/corrupted in list operations
				}
				logger.L().Ctx(ctx).Error("appendGobObjectFromFile - migration tool failed", helpers.Error(runErr), helpers.String("stderr", stderr.String()), helpers.String("path", path))
				// If migration tool fails, treat as corrupted and skip
				return nil
			}

			// Migration tool outputted JSON, unmarshal it into obj
			obj = reflect.New(v.Type().Elem()).Interface().(runtime.Object)
			if unmarshalErr := json.Unmarshal(out.Bytes(), obj); unmarshalErr != nil {
				logger.L().Ctx(ctx).Error("appendGobObjectFromFile - unmarshal migrated JSON failed", helpers.Error(unmarshalErr), helpers.String("path", path))
				return unmarshalErr
			}

			logger.L().Ctx(ctx).Info("appendGobObjectFromFile - external migration successful", helpers.String("path", path))

			// Write modern format back to disk to finish migration
			poolCtx, cancel := poolContext()
			defer cancel()
			beforePool := time.Now()
			conn, err := s.pool.Take(poolCtx)
			if err != nil {
				metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeTimeout, time.Since(beforePool))
				logger.L().Ctx(ctx).Error("appendGobObjectFromFile - failed to take connection for migration save", helpers.Error(err), helpers.String("path", path))
			} else {
				metrics.ObservePoolWait(resourceFromKey(key), metrics.OutcomeAcquired, time.Since(beforePool))
				defer s.pool.Put(conn)
				if _, saveErr := s.saveObject(ctx, conn, key, obj, nil, "", priorityLow, holdPathMigrate); saveErr != nil {
					logger.L().Ctx(ctx).Error("appendGobObjectFromFile - failed to rewrite migrated object", helpers.Error(saveErr), helpers.String("path", path))
				} else {
					logger.L().Ctx(ctx).Info("appendGobObjectFromFile - successfully migrated object to modern format", helpers.String("path", path))
				}
			}
		} else {
			return err
		}
	}

	v.Set(reflect.Append(v, reflect.ValueOf(obj).Elem()))

	return nil
}

func (s *StorageImpl) CalculateChecksum(in runtime.Object) (string, error) {
	// convert to v1beta1 object
	obj, err := s.scheme.ConvertToVersion(in, v1beta1.SchemeGroupVersion)
	if err != nil {
		return "", fmt.Errorf("convert to v1beta1: %w", err)
	}
	utils.RemoveManagedFields(obj.(metav1.Object))
	// add type meta information to the object
	sl := strings.Split(reflect.ValueOf(obj).Elem().Type().String(), ".")
	for len(sl) < 2 {
		sl = append(sl, "")
	}
	obj.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{
		Group:   softwarecomposition.GroupName,
		Version: sl[0],
		Kind:    sl[1],
	})
	b, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal object: %w", err)
	}
	hash, err := utils.CanonicalHash(b)
	if err != nil {
		return "", fmt.Errorf("calculate checksum: %w", err)
	}
	return hash, nil
}

func getNamespaceFromKey(key string) string {
	keySplit := strings.Split(key, "/")
	if len(keySplit) != 4 {
		return ""
	}

	return keySplit[3]
}

// replaceKeyForKind encapsulates the logic of replacing the kind in the key with the given kind.
func replaceKeyForKind(key string, kind string) string {
	keySplit := strings.Split(key, "/")
	keySplit[2] = strings.ToLower(kind)

	return strings.Join(keySplit, "/")
}

type immutableStorage struct{}

// Create is not supported for immutable objects. Objects are generated on the fly and not stored.
func (immutableStorage) Create(_ context.Context, key string, _, _ runtime.Object, _ uint64) error {
	return storage.NewInvalidObjError(key, operationNotSupportedMsg)
}

// Delete is not supported for immutable objects. Objects are generated on the fly and not stored.
func (immutableStorage) Delete(_ context.Context, key string, _ runtime.Object, _ *storage.Preconditions, _ storage.ValidateObjectFunc, _ runtime.Object, _ storage.DeleteOptions) error {
	return storage.NewInvalidObjError(key, operationNotSupportedMsg)
}

// Watch is not supported for immutable objects. Objects are generated on the fly and not stored.
// It returns an idle, event-free watch that closes on client disconnect or Stop:
// a pre-closed channel would send reflectors into a "very short watch" tight retry loop.
// A watch list has nothing to replay here, so it is refused with a non-retriable error
// that makes client-go fall back to list and watch.
func (immutableStorage) Watch(ctx context.Context, key string, opts storage.ListOptions) (watch.Interface, error) {
	if wantsInitialEvents(opts) {
		_, group, resource, _, _, _ := K8sPathToKeys(key)
		return nil, apierrors.NewMethodNotSupported(schema.GroupResource{Group: group, Resource: resource}, "watch with sendInitialEvents")
	}
	return newIdleWatch(ctx), nil
}

// GuaranteedUpdate is not supported for immutable objects. Objects are generated on the fly and not stored.
func (immutableStorage) GuaranteedUpdate(_ context.Context, key string, _ runtime.Object, _ bool, _ *storage.Preconditions, _ storage.UpdateFunc, _ runtime.Object) error {
	return storage.NewInvalidObjError(key, operationNotSupportedMsg)
}

// Count is not supported for immutable objects. Objects are generated on the fly and not stored.
func (immutableStorage) Count(key string) (int64, error) {
	return 0, storage.NewInvalidObjError(key, operationNotSupportedMsg)
}

func (immutableStorage) ReadinessCheck() error {
	return nil
}

// RequestWatchProgress fulfills the storage.Interface
//
// It’s function is only relevant to etcd.
func (immutableStorage) RequestWatchProgress(context.Context) error { return nil }

// Versioner Returns fixed versioner associated with this interface.
func (immutableStorage) Versioner() storage.Versioner {
	return storage.APIObjectVersioner{}
}

// preSaveForCreate distinguishes a rejected time-series report from an oversized
// object whose metadata still needs to be persisted.
func preSaveForCreate(ctx context.Context, processor Processor, key string, obj runtime.Object) error {
	err := processor.PreSave(ctx, obj)
	if !errors.Is(err, ObjectTooLargeError) || errors.Is(err, baseProfileTooLargeError{}) {
		return err
	}
	applyTooLarge(obj)
	logger.L().Debug("Create - too large object, saving metadata only", helpers.String("key", key))
	return nil
}

// applyTooLarge keeps the metadata of an oversized object and clears its spec.
func applyTooLarge(obj runtime.Object) {
	clearSpec(obj)
	metadata := obj.(metav1.Object)
	annotations := metadata.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[helpersv1.StatusMetadataKey] = helpersv1.TooLarge
	metadata.SetAnnotations(annotations)
}

func clearSpec(obj runtime.Object) {
	v := reflect.ValueOf(obj)
	for v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		f := v.FieldByName("Spec")
		if f.IsValid() && f.CanSet() {
			f.Set(reflect.Zero(f.Type()))
		}
	}
}
