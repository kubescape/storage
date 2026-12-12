package file

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

// signalOpenFs lets the test know when the cleanup walk reads a given path.
type signalOpenFs struct {
	afero.Fs
	name   string
	seen   chan struct{}
	resume chan struct{}
	once   sync.Once
}

func (fs *signalOpenFs) Open(name string) (afero.File, error) {
	if name == fs.name {
		fs.once.Do(func() {
			close(fs.seen)
			<-fs.resume
		})
	}
	return fs.Fs.Open(name)
}

// A Create renames its payload into place before its row commits. The per-namespace walk
// sees that payload with no row and must not remove it: the row is rechecked under the
// write lock, which the create still holds.
func TestCleanupWalkKeepsUncommittedCreatePayload(t *testing.T) {
	for _, gated := range []bool{false, true} {
		t.Run(fmt.Sprintf("gated=%t", gated), func(t *testing.T) {
			testCleanupWalkKeepsUncommittedCreatePayload(t, gated)
		})
	}
}

func testCleanupWalkKeepsUncommittedCreatePayload(t *testing.T, gated bool) {
	fs := afero.NewMemMapFs()
	dbPath := filepath.Join(t.TempDir(), "metadata.sq3")
	pool := NewPool(dbPath, 4, 2*time.Second)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	var gate *WriteGate
	var err error
	if gated {
		gate, err = NewWriteGate(context.Background(), pool)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, gate.Close()) })
	}

	// a committed, user-managed record keeps the namespace current, so the walk and not
	// the orphan sweep visits the directory
	committed := cleanupRecord{
		kind: "workloadconfigurationscansummaries", ns: "busy", name: "deployment-old",
		annotations: map[string]string{"kubescape.io/managed-by": "User"},
	}
	require.NoError(t, afero.WriteFile(fs, committed.path(), []byte("payload"), 0644))
	fixture := openFixtureConn(t, pool, dbPath, time.Second)
	require.NoError(t, WriteJSON(fixture, payloadPathToKey(committed.path()), []byte(`{"name":"deployment-old","namespace":"busy","annotations":{"kubescape.io/managed-by":"User"}}`)))

	// the in-flight create: row written and payload renamed into place, not committed
	record := cleanupRecord{kind: "workloadconfigurationscansummaries", ns: "busy", name: "deployment-new"}
	stage := record.path() + ".staged"
	require.NoError(t, afero.WriteFile(fs, stage, []byte("new payload"), 0644))
	metadata := []byte(`{"name":"deployment-new","namespace":"busy"}`)
	writerReady := make(chan struct{})
	writerRelease := make(chan struct{})
	writerDone := make(chan error, 1)
	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(writerRelease) }) }
	defer releaseWriter()
	if gated {
		go func() {
			writerDone <- gate.run(context.Background(), priorityHigh, holdPathLegacyCommit, record.kind, func(_ context.Context, conn *sqlite.Conn) error {
				if err := WriteJSON(conn, payloadPathToKey(record.path()), metadata); err != nil {
					return err
				}
				if err := fs.Rename(stage, record.path()); err != nil {
					return err
				}
				close(writerReady)
				<-writerRelease
				return nil
			})
		}()
	} else {
		writerConn, err := pool.Take(context.Background())
		require.NoError(t, err)
		end, err := sqlitex.ImmediateTransaction(writerConn)
		require.NoError(t, err)
		t.Cleanup(func() {
			if !writerConn.AutocommitEnabled() {
				rollback := errors.New("test rollback")
				end(&rollback)
			}
			pool.Put(writerConn)
		})
		require.NoError(t, WriteJSON(writerConn, payloadPathToKey(record.path()), metadata))
		require.NoError(t, fs.Rename(stage, record.path()))
		close(writerReady)
		go func() {
			<-writerRelease
			var commitErr error
			end(&commitErr)
			writerDone <- commitErr
		}()
	}
	select {
	case <-writerReady:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not prepare the payload")
	}

	sidecar := record.path()[:len(record.path())-len(GobExt)] + MetadataExt
	wrapped := &signalOpenFs{Fs: fs, name: sidecar, seen: make(chan struct{}), resume: make(chan struct{})}
	h := NewResourcesCleanupHandler(wrapped, DefaultStorageRoot, pool, nil, 0, "kubescape", &cleanupDBNamespaceFetcher{}, true)
	h.SetWriteGate(gate)
	done := make(chan error, 1)
	go func() { done <- h.CleanupTask(context.Background(), h.resourceToKindHandler) }()
	select {
	case <-wrapped.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not look at the candidate payload")
	}
	close(wrapped.resume)
	// before the writer commits, the payload must still be there; checked after the
	// goroutines are collected so a failure does not leave them holding connections
	time.Sleep(100 * time.Millisecond)
	stillThere, err := afero.Exists(fs, record.path())
	require.NoError(t, err)
	releaseWriter()
	select {
	case err := <-writerDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not commit")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not finish after the writer committed")
	}
	require.True(t, stillThere, "an uncommitted create is not an orphan")
	exists, err := afero.Exists(fs, record.path())
	require.NoError(t, err)
	require.True(t, exists, "the committed create's payload must survive the walk")
}
