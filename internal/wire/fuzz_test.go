package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

func FuzzReadMsg(f *testing.F) {
	f.Add([]byte{0, 0, 0, 2, '{', '}'})
	f.Add([]byte{0, 0, 0, 10, 'a'})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_ = ReadMsg(bytes.NewReader(data), &Request{})
		runtime.ReadMemStats(&after)
		if after.TotalAlloc-before.TotalAlloc > uint64(4*len(data)+(64<<10)) {
			t.Fatalf("allocated %d bytes for %d input bytes", after.TotalAlloc-before.TotalAlloc, len(data))
		}
	})
}

func FuzzBodyReader(f *testing.F) {
	var body bytes.Buffer
	if err := writeBody(&body, iotest.OneByteReader(strings.NewReader("hello"))); err != nil {
		f.Fatal(err)
	}
	valid := body.Bytes()
	f.Add(valid, uint8(255))
	f.Add(append(bytes.Clone(valid), "trailer"...), uint8(0))
	f.Add([]byte{0, 0, 0, 2, 'h', 'i', 0, 0, 0, 0, 'z'}, uint8(255))
	f.Add([]byte{0, 0, 0, 0}, uint8(3))
	f.Add([]byte{0, 0, 0, 5, 'a', 'b'}, uint8(1))
	f.Add([]byte{0, 0, 0}, uint8(0))
	f.Add([]byte{0x00, 0x40, 0x00, 0x01, 'x'}, uint8(7))
	f.Fuzz(func(t *testing.T, data []byte, step uint8) {
		want, wantLeft, wantErr := decodeChunks(data)
		src := bytes.NewReader(data)
		r := NewBodyReader(src)
		got, err := readInSteps(r, int(step)+1)
		if !bytes.Equal(got, want) {
			t.Fatalf("read %d bytes %q, want %d bytes %q", len(got), clip(got), len(want), clip(want))
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("error %v, want %v", err, wantErr)
		}
		if wantErr == io.EOF && src.Len() != wantLeft {
			t.Fatalf("%d bytes left after the terminating chunk, want %d", src.Len(), wantLeft)
		}
		if n, again := r.Read(make([]byte, 1)); n != 0 || again != err {
			t.Fatalf("read after %v: %d bytes, %v", err, n, again)
		}
		whole, err := readBody(bytes.NewReader(data), MaxMsgBytes)
		switch {
		case wantErr == io.EOF && (err != nil || !bytes.Equal(whole, want)):
			t.Fatalf("readBody: %d bytes, %v; want %d bytes", len(whole), err, len(want))
		case wantErr != io.EOF && (whole != nil || err == nil):
			t.Fatalf("readBody: %d bytes, %v; want an error", len(whole), err)
		}
	})
}

func decodeChunks(data []byte) (body []byte, trailing int, end error) {
	for {
		if len(data) < 4 {
			return body, 0, io.ErrUnexpectedEOF
		}
		n := binary.BigEndian.Uint32(data)
		data = data[4:]
		switch {
		case n == 0:
			return body, len(data), io.EOF
		case n > MaxMsgBytes:
			return body, 0, ErrTooLarge
		case uint32(len(data)) < n:
			return append(body, data...), 0, io.ErrUnexpectedEOF
		}
		body = append(body, data[:n]...)
		data = data[n:]
	}
}

func readInSteps(r io.Reader, size int) ([]byte, error) {
	var out []byte
	buf := make([]byte, size)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, err
		}
	}
}

func clip(b []byte) []byte {
	return b[:min(len(b), 32)]
}
