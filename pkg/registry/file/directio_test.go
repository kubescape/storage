package file

import (
	"bytes"
	"encoding/gob"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ncw/directio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A payload that was cut off, for example by a crash, is an unexpected end of file, whatever
// its size. Get and GetList rely on that error to recognise a corrupted payload.
func TestDirectIOReaderTruncatedPayload(t *testing.T) {
	var payload bytes.Buffer
	require.NoError(t, gob.NewEncoder(&payload).Encode(bytes.Repeat([]byte("x"), 5*directio.BlockSize)))
	for _, size := range []int{directio.BlockSize, directio.BlockSize + 904, 2*directio.BlockSize + 1808, payload.Len() - 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				var got []byte
				done <- gob.NewDecoder(NewDirectIOReader(bytes.NewReader(payload.Bytes()[:size]))).Decode(&got)
			}()
			select {
			case err := <-done:
				assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
			case <-time.After(2 * time.Second):
				t.Fatal("the decoder never returns")
			}
		})
	}
}

func TestDirectIOReaderStopsAtTheEnd(t *testing.T) {
	for _, size := range []int{0, 10, directio.BlockSize, directio.BlockSize + 904} {
		payload := bytes.Repeat([]byte("x"), size)
		r := NewDirectIOReader(bytes.NewReader(payload))
		got := make([]byte, size)
		_, err := io.ReadFull(r, got)
		require.NoError(t, err)
		assert.Equal(t, payload, got)
		for range 2 {
			n, err := r.Read(make([]byte, 1))
			assert.Zero(t, n, "size %d", size)
			assert.ErrorIs(t, err, io.EOF, "size %d", size)
		}
	}
}

// A file written through DirectIOWriter ends where the data ends. Before, Close cut the
// file at the bytes written plus the last partial block once more, so every file carried
// up to a block of stale tail: ten bytes became twenty, and a whole block was written twice.
func TestDirectIOWriterFileEndsWithTheData(t *testing.T) {
	for _, size := range []int{10, directio.BlockSize, directio.BlockSize + 904, 2*directio.BlockSize + 1808, 3 * directio.BlockSize} {
		path := filepath.Join(t.TempDir(), "payload")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		require.NoError(t, err)
		payload := bytes.Repeat([]byte("0123456789"), size/10+1)[:size]
		w := NewDirectIOWriter(f)
		n, err := w.Write(payload)
		require.NoError(t, err)
		require.Equal(t, size, n)
		require.NoError(t, w.Close())
		require.NoError(t, f.Close())
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Len(t, got, size, "size %d", size)
		assert.Equal(t, payload, got, "size %d", size)
	}
}
