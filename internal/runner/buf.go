package runner

import (
	"bytes"
	"fmt"
	"sync"
)

// Default per-stream output caps. A stream keeps its first HeadCap bytes and
// its last TailCap bytes; anything between is dropped and counted.
const (
	DefaultHeadCap = 1 << 20
	DefaultTailCap = 3 << 20
)

// capBuf collects one output stream with bounded memory. It is safe for
// concurrent use.
type capBuf struct {
	headCap, tailCap int

	mu    sync.Mutex
	head  []byte
	tail  []byte // bytes after head; only the last tailCap are kept
	total int64
}

func newCapBuf(headCap, tailCap int) *capBuf {
	return &capBuf{headCap: headCap, tailCap: tailCap}
}

func (b *capBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	b.total += int64(n)
	if room := b.headCap - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		b.tail = append(b.tail, p...)
		if len(b.tail) > 2*b.tailCap {
			copy(b.tail, b.tail[len(b.tail)-b.tailCap:])
			b.tail = b.tail[:b.tailCap]
		}
	}
	return n, nil
}

// Len is the number of bytes written, including dropped ones.
func (b *capBuf) Len() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

// Bytes returns the kept output, with a marker where bytes were dropped.
func (b *capBuf) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	tail := b.tail
	if len(tail) > b.tailCap {
		tail = tail[len(tail)-b.tailCap:]
	}
	out := make([]byte, 0, len(b.head)+len(tail)+64)
	out = append(out, b.head...)
	if dropped := b.total - int64(len(b.head)) - int64(len(tail)); dropped > 0 {
		out = fmt.Appendf(out, "\n[fleet: %d bytes omitted; the node keeps the first %d and last %d bytes of a stream]\n",
			dropped, b.headCap, b.tailCap)
	}
	return append(out, tail...)
}

// TailLines returns the last n lines of output.
func (b *capBuf) TailLines(n int) []byte {
	all := b.Bytes()
	return lastLines(all, n)
}

func lastLines(b []byte, n int) []byte {
	if n <= 0 {
		return nil
	}
	end := len(b)
	if end > 0 && b[end-1] == '\n' {
		end--
	}
	i := end
	for range n {
		j := bytes.LastIndexByte(b[:i], '\n')
		if j < 0 {
			return b
		}
		i = j
	}
	return b[i+1:]
}
