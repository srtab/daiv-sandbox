package wire

import (
	"encoding/binary"
	"io"
	"sync"
)

const frameHeaderSize = 12

var frameBufs = sync.Pool{New: func() any { return new([]byte) }}

// frameWriter joins a yamux data frame's header to the body that yamux v0.1.2's sendLoop writes right after it,
// so each frame is one write; a write sequence that does not match goes down as it came.
type frameWriter struct {
	io.ReadWriteCloser
	hdr  [frameHeaderSize]byte
	held bool
}

func (w *frameWriter) Write(p []byte) (int, error) {
	if w.held {
		w.held = false
		if len(p) == int(binary.BigEndian.Uint32(w.hdr[8:])) {
			return w.writeFrame(p)
		}
		if _, err := w.ReadWriteCloser.Write(w.hdr[:]); err != nil {
			return 0, err
		}
	}
	if len(p) == frameHeaderSize && p[0] == 0 && p[1] == 0 && binary.BigEndian.Uint32(p[8:]) > 0 {
		copy(w.hdr[:], p)
		w.held = true
		return len(p), nil
	}
	return w.ReadWriteCloser.Write(p)
}

func (w *frameWriter) writeFrame(body []byte) (int, error) {
	buf := frameBufs.Get().(*[]byte)
	*buf = append(append((*buf)[:0], w.hdr[:]...), body...)
	n, err := w.ReadWriteCloser.Write(*buf)
	frameBufs.Put(buf)
	return max(n-frameHeaderSize, 0), err
}
