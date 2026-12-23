package file

import (
	"errors"
	"io"

	"github.com/ncw/directio"
	"github.com/spf13/afero"
)

// DirectIOReader is a reader that reads data from the underlying reader using direct I/O.
type DirectIOReader struct {
	buf     []byte
	bufSize int
	off     int
	rd      io.Reader
}

var _ io.ByteReader = (*DirectIOReader)(nil)

var _ io.Reader = (*DirectIOReader)(nil)

func NewDirectIOReader(rd io.Reader) *DirectIOReader {
	return &DirectIOReader{
		buf: directio.AlignedBlock(directio.BlockSize),
		rd:  rd,
	}
}

func (d *DirectIOReader) Read(p []byte) (int, error) {
	// read data from the underlying reader if the buffer is empty
	if d.off == d.bufSize {
		d.off = 0
		var err error
		d.bufSize, err = io.ReadFull(d.rd, d.buf)
		if err != nil && (!errors.Is(err, io.ErrUnexpectedEOF) || d.bufSize == 0) {
			return 0, err
		}
	}
	// copy data to the buffer, without the stale bytes behind a partial block
	n := copy(p, d.buf[d.off:d.bufSize])
	d.off += n
	return n, nil
}

func (d *DirectIOReader) ReadByte() (byte, error) {
	p := make([]byte, 1)
	n, err := d.Read(p)
	if n == 1 {
		return p[0], nil
	}
	return 0, err
}

// maxDirectIOWriteSize caps the buffer of DirectIOWriter. It must be a multiple of
// directio.BlockSize.
const maxDirectIOWriteSize = 1 << 20

// DirectIOWriter is a writer that writes data to the underlying writer using direct I/O.
// Each write is synchronous, so its buffer starts at one block and doubles up to
// maxDirectIOWriteSize: a large file needs few writes, a small one no large buffer.
type DirectIOWriter struct {
	buf      []byte
	fileSize int64
	off      int
	wr       afero.File
}

var _ io.Writer = (*DirectIOWriter)(nil)

func NewDirectIOWriter(wr afero.File) *DirectIOWriter {
	return &DirectIOWriter{
		buf: directio.AlignedBlock(directio.BlockSize),
		wr:  wr,
	}
}

// Close flushes the used blocks of the buffer and cuts the file back to the bytes written:
// fileSize already counts the bytes still in the buffer, so the file ends at fileSize.
func (d *DirectIOWriter) Close() error {
	used := (d.off + directio.BlockSize - 1) / directio.BlockSize * directio.BlockSize
	_, err := d.wr.Write(d.buf[:used])
	if err != nil {
		return err
	}
	return d.wr.Truncate(d.fileSize)
}

func (d *DirectIOWriter) Write(p []byte) (int, error) {
	pointer := 0
	for pointer < len(p) {
		// copy data to the buffer
		var n int
		if len(p)-pointer > len(d.buf)-d.off {
			// too big, copy only the fitting data to the buffer
			n = copy(d.buf[d.off:], p[pointer:pointer+len(d.buf)-d.off])
			// write data to the underlying writer
			_, err := d.wr.Write(d.buf)
			if err != nil {
				return pointer, err
			}
			d.off = 0
			if len(d.buf) < maxDirectIOWriteSize {
				d.buf = directio.AlignedBlock(2 * len(d.buf))
			}
		} else {
			n = copy(d.buf[d.off:], p[pointer:])
			d.off += n
		}
		pointer += n
	}
	d.fileSize += int64(pointer)
	return pointer, nil
}
