package xfer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"sync"
)

// A file of PartsFrom bytes or more can travel as parts, each in its own
// HTTP request between a node and the plane, so that a slow connection holds
// up its part only. The transfer stream then has an entry without content
// for it, tagged with the size. Smaller files were not reliably faster in
// parts when measured.
const (
	PartSize  = 1 << 20
	PartsFrom = 16 << 20

	paxParts = "FLEET.parts"
)

// FetchFunc writes the parts of the next file that travels apart from the
// stream, of size bytes, to w. It returns how many bytes from the start on
// have arrived.
type FetchFunc func(size int64, w io.WriterAt) (int64, error)

// partsSize is the size of a file whose content is not in the stream.
func partsSize(hdr *tar.Header) (size int64, apart bool, err error) {
	v, apart := hdr.PAXRecords[paxParts]
	if apart {
		if size, err = strconv.ParseInt(v, 10, 64); err != nil || size <= 0 {
			err = fmt.Errorf("%s: bad size %q", hdr.Name, v)
		}
	}
	return size, apart, err
}

// PartAt returns where part i of a file of size bytes starts, and its
// length: 0 if there is no such part.
func PartAt(size, i int64) (off, n int64) {
	if i < 0 || i > (size-1)/PartSize {
		return 0, 0
	}
	return i * PartSize, min(PartSize, size-i*PartSize)
}

// Part is a part on its way, compressed or not.
type Part struct {
	*io.SectionReader
	Gzip bool
}

// NewPart returns a part that holds data.
func NewPart(data []byte, gz bool) Part {
	return Part{io.NewSectionReader(bytes.NewReader(data), 0, int64(len(data))), gz}
}

// PartPacker makes parts, one at a time, to need one compressor and buffer
// for all of a transfer.
type PartPacker struct {
	mu  sync.Mutex
	zw  *gzip.Writer
	buf bytes.Buffer
}

// Pack returns the n bytes of f at off, compressed if that makes them
// smaller. If not, the part reads from f, which must stay open.
func (p *PartPacker) Pack(f *os.File, off, n int64) (Part, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf.Reset()
	if p.zw == nil {
		p.zw, _ = gzip.NewWriterLevel(&p.buf, gzip.BestSpeed)
	}
	p.zw.Reset(&p.buf)
	if _, err := io.CopyN(p.zw, io.NewSectionReader(f, off, n), n); err != nil {
		return Part{}, &fs.PathError{Op: "read", Path: f.Name(), Err: err}
	}
	p.zw.Close() //nolint:errcheck // a Buffer takes everything
	if int64(p.buf.Len()) < n {
		return NewPart(bytes.Clone(p.buf.Bytes()), true), nil
	}
	return Part{io.NewSectionReader(f, off, n), false}, nil
}

// UnpackPart writes a part of n bytes to w. It never writes more, whatever r
// unpacks to.
func UnpackPart(w io.Writer, r io.Reader, gz bool, n int64) error {
	if gz {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		r = zr
	}
	if _, err := io.CopyN(w, r, n); err != nil {
		return err
	}
	if _, err := io.ReadFull(r, make([]byte, 1)); err != io.EOF {
		return errors.Join(errors.New("a part is longer than it should be"), err)
	}
	return nil
}
