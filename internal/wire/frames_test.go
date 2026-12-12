package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

func yamuxHeader(version, typ byte, length uint32) []byte {
	h := make([]byte, 12)
	h[0], h[1] = version, typ
	binary.BigEndian.PutUint32(h[4:], 1)
	binary.BigEndian.PutUint32(h[8:], length)
	return h
}

type writeLog struct {
	mu     sync.Mutex
	writes [][]byte
	accept int
	err    error
}

func (w *writeLog) Read([]byte) (int, error) { return 0, io.EOF }
func (w *writeLog) Close() error             { return nil }

func (w *writeLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return min(len(p), w.accept), w.err
	}
	w.writes = append(w.writes, bytes.Clone(p))
	return len(p), nil
}

func (w *writeLog) all() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

func writeAll(t *testing.T, w io.Writer, writes ...[]byte) {
	t.Helper()
	for _, p := range writes {
		if n, err := w.Write(p); n != len(p) || err != nil {
			t.Fatalf("Write(%d bytes) = %d, %v", len(p), n, err)
		}
	}
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func TestFrameWriterJoinsADataHeaderWithItsBody(t *testing.T) {
	var log writeLog
	fw := &frameWriter{ReadWriteCloser: &log}
	d1, wu, d2, b2 := yamuxHeader(0, 0, 5), yamuxHeader(0, 1, 1<<18), yamuxHeader(0, 0, 9), []byte("123456789")

	if n, err := fw.Write(d1); n != len(d1) || err != nil || len(log.all()) != 0 {
		t.Fatalf("header: %d, %v, %d writes passed down", n, err, len(log.all()))
	}
	writeAll(t, fw, []byte("hello"), wu, d2, b2)
	want := [][]byte{cat(d1, []byte("hello")), wu, cat(d2, b2)}
	if got := log.all(); !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("writes passed down:\n got %q\nwant %q", got, want)
	}
}

func TestFrameWriterPassesOtherWritesThrough(t *testing.T) {
	d5 := yamuxHeader(0, 0, 5)
	for name, writes := range map[string][][]byte{
		"window update":          {yamuxHeader(0, 1, 1<<18)},
		"ping":                   {yamuxHeader(0, 2, 7)},
		"go away":                {yamuxHeader(0, 3, 0)},
		"empty data frame":       {yamuxHeader(0, 0, 0)},
		"another version":        {yamuxHeader(1, 0, 5), []byte("hello")},
		"header and body joined": {cat(d5, []byte("hello"))},
		"not 12 bytes":           {d5[:11], cat(d5, []byte("x"))},
		"body of another length": {d5, []byte("hey")},
		"header after a header":  {d5, yamuxHeader(0, 1, 1)},
		"empty write after":      {d5, {}},
	} {
		t.Run(name, func(t *testing.T) {
			var log writeLog
			writeAll(t, &frameWriter{ReadWriteCloser: &log}, writes...)
			if got := log.all(); !slices.EqualFunc(got, writes, bytes.Equal) {
				t.Fatalf("writes passed down:\n got %q\nwant %q", got, writes)
			}
		})
	}
}

func TestFrameWriterHoldsADataHeaderAfterAMismatch(t *testing.T) {
	var log writeLog
	d5, d3 := yamuxHeader(0, 0, 5), yamuxHeader(0, 0, 3)
	writeAll(t, &frameWriter{ReadWriteCloser: &log}, d5, d3, []byte("abc"))
	if got, want := log.all(), [][]byte{d5, cat(d3, []byte("abc"))}; !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("writes passed down:\n got %q\nwant %q", got, want)
	}
}

func TestFrameWriterReportsWriteErrors(t *testing.T) {
	boom := errors.New("boom")
	d5 := yamuxHeader(0, 0, 5)
	for name, c := range map[string]struct {
		accept int
		next   []byte
		want   int
	}{
		"body cut short":        {accept: 15, next: []byte("hello"), want: 3},
		"header cut short":      {accept: 5, next: []byte("hello"), want: 0},
		"header before another": {accept: 12, next: []byte("hey"), want: 0},
	} {
		t.Run(name, func(t *testing.T) {
			log := writeLog{accept: c.accept, err: boom}
			fw := &frameWriter{ReadWriteCloser: &log}
			writeAll(t, fw, d5)
			if n, err := fw.Write(c.next); n != c.want || !errors.Is(err, boom) {
				t.Fatalf("got %d, %v; want %d, boom", n, err, c.want)
			}
		})
	}
}

type recordingConn struct {
	net.Conn
	log *writeLog
}

func (c recordingConn) Write(p []byte) (int, error) {
	_, _ = c.log.Write(p)
	return c.Conn.Write(p)
}

func TestSessionsWriteEachFrameInOneWrite(t *testing.T) {
	a, b := net.Pipe()
	var cliLog, srvLog writeLog
	cli, err := ClientSession(recordingConn{a, &cliLog})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	srv, err := ServerSession(recordingConn{b, &srvLog})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	payload := bytes.Repeat([]byte("0123456789abcdef"), 600<<10/16)
	got := make(chan []byte, 1)
	go func() {
		st, err := srv.AcceptStream()
		if err != nil {
			got <- nil
			return
		}
		data, _ := io.ReadAll(st)
		_, _ = st.Write(data[:1<<10])
		st.Close()
		got <- data
	}()
	st, err := cli.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, st, []byte("x"), payload[:100<<10], payload)
	st.Close()
	want := cat([]byte("x"), payload[:100<<10], payload)
	if data := <-got; !bytes.Equal(data, want) {
		t.Fatalf("server read %d bytes, want %d", len(data), len(want))
	}
	if echo, err := io.ReadAll(st); err != nil || !bytes.Equal(echo, want[:1<<10]) {
		t.Fatalf("client read %d bytes, %v", len(echo), err)
	}

	for side, log := range map[string]*writeLog{"client": &cliLog, "server": &srvLog} {
		data := 0
		for _, w := range log.all() {
			size := 12
			if w[1] == 0 {
				size += int(binary.BigEndian.Uint32(w[8:12]))
				data++
			}
			if len(w) != size {
				t.Fatalf("%s: a %d-byte write of frame type %d with length %d is not one whole frame",
					side, len(w), w[1], binary.BigEndian.Uint32(w[8:12]))
			}
		}
		if data == 0 {
			t.Fatalf("%s: no data frames written", side)
		}
	}
}

const frameWriterYamux = "v0.1.2"

func TestYamuxIsTheVersionFrameWriterWasCheckedAgainst(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(mod)) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "github.com/hashicorp/yamux" {
			if f[1] != frameWriterYamux {
				t.Fatalf("yamux is %s: check that Session.sendLoop still writes a data frame's header and then its "+
					"body as two writes (frameWriter relies on it), then move this pin from %s", f[1], frameWriterYamux)
			}
			return
		}
	}
	t.Fatal("go.mod does not require github.com/hashicorp/yamux")
}
