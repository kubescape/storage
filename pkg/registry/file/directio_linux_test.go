package file

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/ncw/directio"
	"github.com/stretchr/testify/require"
)

func TestDirectIOWriterODirect(t *testing.T) {
	const block = directio.BlockSize
	// The first two buffers hold one and two blocks. By the time the
	// writer reaches its maximum buffer it has flushed max - block bytes.
	for _, size := range []int{block, block + 1, 3 * block, 3*block + 1, maxDirectIOWriteSize, 2*maxDirectIOWriteSize + 17} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			// Open directly so an ordinary-file fallback cannot pass this test.
			f, err := os.OpenFile(filepath.Join(t.TempDir(), "payload"), os.O_CREATE|os.O_RDWR|syscall.O_DIRECT, 0o600)
			if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) {
				t.Skipf("filesystem does not support O_DIRECT: %v", err)
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, f.Close()) })

			payload := bytes.Repeat([]byte("0123456789"), size/10+1)[:size]
			w := NewDirectIOWriter(f)
			n, err := w.Write(payload)
			require.NoError(t, err)
			require.Equal(t, size, n)
			require.NoError(t, w.Close())

			info, err := f.Stat()
			require.NoError(t, err)
			require.Equal(t, int64(size), info.Size())

			_, err = f.Seek(0, io.SeekStart)
			require.NoError(t, err)
			// Request whole blocks even when the final block was truncated.
			got := directio.AlignedBlock((size + block - 1) / block * block)
			n, err = f.Read(got)
			require.NoError(t, err)
			require.Equal(t, size, n)
			require.True(t, bytes.Equal(payload, got[:n]), "the file differs from the payload")
		})
	}
}
