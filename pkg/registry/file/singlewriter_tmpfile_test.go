package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/storage"
)

// failingStagingFs hands out staging files that fail on Write or on Close.
type failingStagingFs struct {
	afero.Fs
	writeErr, closeErr, removeErr error
}

func (fs *failingStagingFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil || !isLegacyStagingFile(filepath.Base(name)) {
		return f, err
	}
	return &failingStagingFile{File: f, fs: fs}, nil
}

func (fs *failingStagingFs) Remove(name string) error {
	if fs.removeErr != nil {
		return fs.removeErr
	}
	return fs.Fs.Remove(name)
}

type failingStagingFile struct {
	afero.File
	fs *failingStagingFs
}

func (f *failingStagingFile) Write(p []byte) (int, error) {
	if f.fs.writeErr != nil {
		return 0, f.fs.writeErr
	}
	return f.File.Write(p)
}

func (f *failingStagingFile) Close() error {
	return errors.Join(f.File.Close(), f.fs.closeErr)
}

// TestSingleWriter_FailedPayloadWriteRemovesTempFile checks that a payload that
// could not be written leaves no staging file, and that the caller gets the cause.
func TestSingleWriter_FailedPayloadWriteRemovesTempFile(t *testing.T) {
	injected := errors.New("injected payload failure")
	for _, tc := range []struct {
		name     string
		noteSize int
		fail     failingStagingFs
		wantErr  string
		wantLeft int
	}{
		// a payload over one block is flushed by the encoder, a smaller one by Close
		{name: "encode", noteSize: 8192, fail: failingStagingFs{writeErr: injected}, wantErr: "encode payload"},
		{name: "flush", fail: failingStagingFs{writeErr: injected}, wantErr: "close directIOWriter"},
		{name: "close", fail: failingStagingFs{closeErr: injected}, wantErr: "close payload file"},
		{name: "remove fails too", fail: failingStagingFs{writeErr: injected, removeErr: errors.New("injected remove failure")}, wantErr: "close directIOWriter", wantLeft: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableSingleWriter(t)
			si, cleanup := newSingleWriterTestStorage(t)
			defer cleanup()
			memFs := si.appFs
			tc.fail.Fs = memFs
			ctx := context.Background()
			key := testProfileKey("tmpfile")
			create := func() error {
				return si.Create(ctx, key, &softwarecomposition.ContainerProfile{
					ObjectMeta: metav1.ObjectMeta{Name: "tmpfile", Namespace: "ns1", Annotations: map[string]string{"note": strings.Repeat("a", tc.noteSize)}},
				}, &softwarecomposition.ContainerProfile{}, 0)
			}
			update := func() error {
				return si.GuaranteedUpdate(ctx, key, &softwarecomposition.ContainerProfile{}, false, nil,
					func(input runtime.Object, _ storage.ResponseMeta) (runtime.Object, *uint64, error) {
						cur := input.(*softwarecomposition.ContainerProfile).DeepCopy()
						cur.Labels = map[string]string{"updated": "true"}
						return cur, nil, nil
					}, nil)
			}
			requireFails := func(op string, write func() error) {
				t.Helper()
				si.appFs = &tc.fail
				err := write()
				si.appFs = memFs
				require.ErrorIs(t, err, injected)
				require.ErrorContains(t, err, tc.wantErr)
				left, err := afero.Glob(memFs, filepath.Join(filepath.Dir(key), "*"+GobExt+".t.*"))
				require.NoError(t, err)
				assert.Len(t, left, tc.wantLeft, "staging files left by a failed %s", op)
				for _, path := range left {
					require.NoError(t, memFs.Remove(path))
				}
			}

			requireFails("create", create)
			require.NoError(t, create())
			requireFails("update", update)

			got := &softwarecomposition.ContainerProfile{}
			require.NoError(t, si.Get(ctx, key, storage.GetOptions{}, got))
			require.Equal(t, "1", got.ResourceVersion, "a failed update must keep the stored object")
			require.NoError(t, update())
		})
	}
}
