package file

import (
	"context"
	"fmt"
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/install"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/storage"
)

const continueTestPrefix = "/spdx.softwarecomposition.kubescape.io/sbomsyfts/"

// listPage is one GetList call: the names on the page and its continue token.
type listPage struct {
	names []string
	next  string
}

// pageThrough lists from the first page until a page has no continue token.
func pageThrough(t *testing.T, list func(cont string) listPage) []listPage {
	t.Helper()
	var pages []listPage
	cont := ""
	for {
		p := list(cont)
		pages = append(pages, p)
		if p.next == "" {
			return pages
		}
		require.Less(t, len(pages), 100, "paging does not end")
		cont = p.next
	}
}

// requireNoEmptyPageAfterToken checks the pages of one list: together they hold
// want in order, and every continue token leads to a page with items.
func requireNoEmptyPageAfterToken(t *testing.T, pages []listPage, want []string, name string) {
	t.Helper()
	var got []string
	for i, p := range pages {
		got = append(got, p.names...)
		if i > 0 {
			assert.NotEmpty(t, p.names, "%s: page %d came from a continue token but is empty", name, i+1)
		}
	}
	assert.Equal(t, want, got, name)
}

func newContinueTestStorage(t *testing.T) *StorageImpl {
	t.Helper()
	pool := NewTestPool(t.TempDir())
	require.NotNil(t, pool)
	t.Cleanup(func() { _ = pool.Close() })
	sch := runtime.NewScheme()
	install.Install(sch)
	return NewStorageImpl(afero.NewMemMapFs(), DefaultStorageRoot, pool, nil, sch).(*StorageImpl)
}

func createSBOMs(t *testing.T, s *StorageImpl, namespace string, n int, label func(i int) string) []string {
	t.Helper()
	var names []string
	for i := range n {
		name := fmt.Sprintf("sbom-%02d", i)
		obj := &v1beta1.SBOMSyft{ObjectMeta: v1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"app": label(i)}}}
		require.NoError(t, s.Create(context.Background(), continueTestPrefix+namespace+"/"+name, obj, nil, 0))
		names = append(names, name)
	}
	return names
}

// TestStorageImpl_GetList_ExactFitPageHasNoContinue: a page that fills limit
// with the last stored object is the last page. Before the fix it carried a
// continue token whose page was empty (e.g. 2 objects, limit 1: pages [a] [b] []).
// Rows of another namespace stored after the listed ones must not count as
// "more". Covers GetList and GetListWithConn, metadata and fullSpec lists.
func TestStorageImpl_GetList_ExactFitPageHasNoContinue(t *testing.T) {
	everyone := func(int) string { return "foo" }
	for n := 0; n <= 5; n++ {
		s := newContinueTestStorage(t)
		want := createSBOMs(t, s, "default", n, everyone)
		createSBOMs(t, s, "other", 3, everyone) // stored after: higher rowids

		for _, limit := range []int64{1, 2, 3, 5, 6} {
			for _, rv := range []string{"", softwarecomposition.ResourceVersionFullSpec} {
				for _, withConn := range []bool{false, true} {
					name := fmt.Sprintf("n=%d limit=%d rv=%q withConn=%v", n, limit, rv, withConn)
					pages := pageThrough(t, func(cont string) listPage {
						opts := storage.ListOptions{ResourceVersion: rv, Predicate: storage.SelectionPredicate{
							Label: labels.Everything(), Field: fields.Everything(), GetAttrs: storage.DefaultNamespaceScopedAttr,
							Limit: limit, Continue: cont,
						}}
						list := &v1beta1.SBOMSyftList{}
						if withConn {
							conn, err := s.pool.Take(context.Background())
							require.NoError(t, err)
							defer s.pool.Put(conn)
							require.NoError(t, s.GetListWithConn(context.Background(), conn, continueTestPrefix+"default", opts, list), name)
						} else {
							require.NoError(t, s.GetList(context.Background(), continueTestPrefix+"default", opts, list), name)
						}
						var names []string
						for _, it := range list.Items {
							names = append(names, it.Name)
						}
						return listPage{names: names, next: list.Continue}
					})
					requireNoEmptyPageAfterToken(t, pages, want, name)
					wantPages := max(1, (int64(n)+limit-1)/limit)
					assert.Len(t, pages, int(wantPages), name)
				}
			}
		}
	}
}

// TestStorageImpl_GetList_ContinueKeptWhenRowsFollowThatFailTheSelector: the
// check looks at stored rows, not at the selector (as the etcd3 store does). A
// full page followed only by rows the selector drops keeps its token, and the
// next page is empty.
func TestStorageImpl_GetList_ContinueKeptWhenRowsFollowThatFailTheSelector(t *testing.T) {
	s := newContinueTestStorage(t)
	createSBOMs(t, s, "default", 4, func(i int) string {
		if i < 2 {
			return "foo"
		}
		return "bar"
	})
	list := func(cont string) *v1beta1.SBOMSyftList {
		out := &v1beta1.SBOMSyftList{}
		require.NoError(t, s.GetList(context.Background(), continueTestPrefix+"default", storage.ListOptions{Predicate: storage.SelectionPredicate{
			Label: labels.SelectorFromSet(labels.Set{"app": "foo"}), Field: fields.Everything(), GetAttrs: storage.DefaultNamespaceScopedAttr,
			Limit: 2, Continue: cont,
		}}, out))
		return out
	}
	first := list("")
	require.Len(t, first.Items, 2)
	require.NotEmpty(t, first.Continue, "rows are stored after the page")
	second := list(first.Continue)
	assert.Empty(t, second.Items)
	assert.Empty(t, second.Continue)
}

// TestObjectStore_ListExactFitPageHasNoContinue: the SQLite-native store pages
// the same way, for both list variants.
func TestObjectStore_ListExactFitPageHasNoContinue(t *testing.T) {
	e := newObjectStoreEnv(t)
	want := []string{"ef-a", "ef-b", "ef-c", "ef-d"}
	for _, n := range want {
		e.create(e.plain(n))
	}
	for _, rv := range []string{softwarecomposition.ResourceVersionMetadata, softwarecomposition.ResourceVersionFullSpec} {
		for _, limit := range []int64{1, 2, 4} {
			name := fmt.Sprintf("rv=%s limit=%d", rv, limit)
			pages := pageThrough(t, func(cont string) listPage {
				out := &softwarecomposition.ContainerProfileList{}
				opts := storage.ListOptions{ResourceVersion: rv, Predicate: storage.SelectionPredicate{Limit: limit, Continue: cont}, Recursive: true}
				require.NoError(t, e.store.GetList(e.ctx, testCPPrefix+e.ns, opts, out), name)
				var names []string
				for _, it := range out.Items {
					names = append(names, it.Name)
				}
				return listPage{names: names, next: out.Continue}
			})
			requireNoEmptyPageAfterToken(t, pages, want, name)
			assert.Len(t, pages, int(int64(len(want))/limit), name)
		}
	}
}
