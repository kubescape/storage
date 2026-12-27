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
	"github.com/spf13/afero"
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

// writeSizes records the size of each write to the file.
type writeSizes struct {
	afero.File
	sizes []int
}

func (w *writeSizes) Write(p []byte) (int, error) {
	w.sizes = append(w.sizes, len(p))
	return w.File.Write(p)
}

func TestDirectIOWriterWriteSizes(t *testing.T) {
	const block = directio.BlockSize
	tests := []struct {
		size      int
		maxWrites int
		wantBytes int
	}{
		{size: 10, maxWrites: 1, wantBytes: block},
		{size: block, maxWrites: 1, wantBytes: block},
		{size: 3 * block, maxWrites: 2, wantBytes: 3 * block},
		{size: 3*block + 10, maxWrites: 3, wantBytes: 4 * block},
		{size: 61_500_000, maxWrites: 70, wantBytes: 15015 * block},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.size), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "payload")
			f, err := os.Create(path)
			require.NoError(t, err)
			file := &writeSizes{File: f}
			payload := bytes.Repeat([]byte("0123456789"), tt.size/10+1)[:tt.size]

			w := NewDirectIOWriter(file)
			// Several calls, with an uneven size, as the gob encoder does.
			for rest := payload; len(rest) > 0; {
				n := min(len(rest), 100_003)
				_, err := w.Write(rest[:n])
				require.NoError(t, err)
				rest = rest[n:]
			}
			require.NoError(t, w.Close())
			require.NoError(t, f.Close())

			assert.LessOrEqual(t, len(file.sizes), tt.maxWrites)
			total := 0
			for _, size := range file.sizes {
				assert.Zero(t, size%block, "direct I/O needs whole blocks, got %d", size)
				total += size
			}
			assert.Equal(t, tt.wantBytes, total)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(payload, got), "the file differs from the payload")
		})
	}
}
