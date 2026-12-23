package wire

import (
	"encoding/binary"
	"io"
	"net"
)

// Duplex carries raw bytes over a stream and ends each direction in band, because yamux resets a stream
// StreamCloseTimeout after its own half-close. Writes must not overlap.
type Duplex struct {
	net.Conn
	r   io.Reader
	buf []byte
}

func NewDuplex(stream net.Conn) *Duplex {
	return &Duplex{Conn: stream, r: NewBodyReader(stream)}
}

func (d *Duplex) Read(p []byte) (int, error) { return d.r.Read(p) }

func (d *Duplex) Write(p []byte) (n int, err error) {
	for len(p) > 0 {
		chunk := p[:min(len(p), bodyChunk)]
		d.buf = append(binary.BigEndian.AppendUint32(d.buf[:0], uint32(len(chunk))), chunk...)
		if _, err := d.Conn.Write(d.buf); err != nil {
			return n, err
		}
		n, p = n+len(chunk), p[len(chunk):]
	}
	return n, nil
}

func (d *Duplex) CloseWrite() error {
	_, err := d.Conn.Write(make([]byte, 4))
	return err
}
