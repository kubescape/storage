package file

import (
	"context"
	"errors"
	"testing"
	"time"

	mapset "github.com/deckarep/golang-set/v2"
	"github.com/spf13/afero"
	corev1 "k8s.io/api/core/v1"
	"zombiezen.com/go/sqlite"
)

type failingNamespaceFetcher struct{}

func (failingNamespaceFetcher) FetchNodes(context.Context) ([]corev1.Node, error) { return nil, nil }
func (failingNamespaceFetcher) FetchResources(string) (ResourceMaps, error) {
	return ResourceMaps{}, nil
}
func (failingNamespaceFetcher) FetchRunningContainers(context.Context) (mapset.Set[string], mapset.Set[string], error) {
	return mapset.NewSet[string](), mapset.NewSet[string](), nil
}
func (failingNamespaceFetcher) ListNamespaces(*sqlite.Conn) ([]string, error) {
	return nil, errors.New("namespaces are not available")
}

// A zero interval runs the task once. When that one run fails it must still return
// instead of retrying with no pause between attempts.
func TestRunCleanupTaskRunsOnceWithZeroIntervalWhenTheTaskFails(t *testing.T) {
	pool := NewTestPool(t.TempDir())
	t.Cleanup(func() { _ = pool.Close() })
	h := NewResourcesCleanupHandler(afero.NewMemMapFs(), DefaultStorageRoot, pool, nil, 0, "kubescape", failingNamespaceFetcher{}, false)

	done := make(chan struct{})
	go func() {
		h.RunCleanupTask(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunCleanupTask kept retrying the failed run with a zero interval")
	}
}
