package proto

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ErrFrameTooLarge is returned when a frame exceeds the size limits.
var ErrFrameTooLarge = errors.New("proto: frame too large")

// Encode returns the wire form of f. It validates f first.
func Encode(f *Frame) ([]byte, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	hdr, err := json.Marshal(&f.Header)
	if err != nil {
		return nil, fmt.Errorf("proto: encode header: %w", err)
	}
	if len(hdr) > MaxHeaderSize {
		return nil, ErrFrameTooLarge
	}
	buf := make([]byte, 0, 1+binary.MaxVarintLen32+len(hdr)+len(f.Payload))
	buf = append(buf, FormatV1)
	buf = binary.AppendUvarint(buf, uint64(len(hdr)))
	buf = append(buf, hdr...)
	buf = append(buf, f.Payload...)
	return buf, nil
}

// Decode parses one frame from its wire form and validates it. The returned
// frame's payload aliases b.
func Decode(b []byte) (*Frame, error) {
	if len(b) > MaxFrameSize {
		return nil, ErrFrameTooLarge
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("proto: empty frame")
	}
	if b[0] != FormatV1 {
		return nil, fmt.Errorf("proto: unsupported frame format %d", b[0])
	}
	n, w := binary.Uvarint(b[1:])
	if w <= 0 {
		return nil, fmt.Errorf("proto: bad header length")
	}
	if n > MaxHeaderSize {
		return nil, ErrFrameTooLarge
	}
	start := 1 + w
	if uint64(len(b)-start) < n {
		return nil, fmt.Errorf("proto: truncated header")
	}
	end := start + int(n)

	var f Frame
	if err := json.Unmarshal(b[start:end], &f.Header); err != nil {
		return nil, fmt.Errorf("proto: decode header: %w", err)
	}
	if end < len(b) {
		f.Payload = b[end:]
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// Writer writes length-prefixed frames to a byte stream such as a Unix socket
// or named pipe. It is not safe for concurrent use.
type Writer struct {
	w   io.Writer
	buf []byte
}

// NewWriter returns a Writer that writes frames to w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// WriteFrame encodes f and writes it with a uvarint length prefix.
func (w *Writer) WriteFrame(f *Frame) error {
	b, err := Encode(f)
	if err != nil {
		return err
	}
	w.buf = binary.AppendUvarint(w.buf[:0], uint64(len(b)))
	w.buf = append(w.buf, b...)
	_, err = w.w.Write(w.buf)
	return err
}

// Reader reads length-prefixed frames written by a Writer. It is not safe for
// concurrent use.
type Reader struct {
	r *bufio.Reader
}

// NewReader returns a Reader that reads frames from r.
func NewReader(r io.Reader) *Reader { return &Reader{r: bufio.NewReader(r)} }

// ReadFrame reads and decodes the next frame. It returns io.EOF at a clean end
// of stream and io.ErrUnexpectedEOF if the stream ends inside a frame.
func (r *Reader) ReadFrame() (*Frame, error) {
	n, err := binary.ReadUvarint(r.r)
	if err != nil {
		return nil, err
	}
	if n > MaxFrameSize {
		return nil, ErrFrameTooLarge
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r.r, b); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return Decode(b)
}
