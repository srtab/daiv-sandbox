package docker

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

func stdFrame(t stdcopy.StdType, payload string) []byte {
	b := make([]byte, 8, 8+len(payload))
	b[0] = byte(t)
	binary.BigEndian.PutUint32(b[4:], uint32(len(payload)))
	return append(b, payload...)
}

func attachPair(t *testing.T) (*attachConn, net.Conn) {
	t.Helper()
	ours, peer := net.Pipe()
	t.Cleanup(func() { ours.Close(); peer.Close() })
	resp := types.HijackedResponse{Conn: ours, Reader: bufio.NewReader(ours)}
	return newAttachConn(resp, "0123456789abcdef0123", "agent attach"), peer
}

// feed writes each chunk to peer as its own write, then closes it.
func feed(peer net.Conn, chunks ...[]byte) {
	go func() {
		for _, c := range chunks {
			if _, err := peer.Write(c); err != nil {
				return
			}
		}
		peer.Close()
	}()
}

// readAll reads with a size-byte buffer until an error, failing on a Read that returns nothing and no error.
func readAll(t *testing.T, r io.Reader, size int) ([]byte, error) {
	t.Helper()
	var got []byte
	buf := make([]byte, size)
	for {
		n, err := r.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			return got, err
		}
		if n == 0 {
			t.Fatal("Read returned 0 bytes and no error")
		}
	}
}

func TestAttachConnReadsFramesAcrossReads(t *testing.T) {
	a, peer := attachPair(t)
	split := stdFrame(stdcopy.Stdout, "split frame")
	feed(peer,
		stdFrame(stdcopy.Stdout, "hello world"),
		stdFrame(stdcopy.Stdout, ""),
		split[:3], split[3:10], split[10:],
		stdFrame(stdcopy.Stdin, "-in"),
	)
	got, err := readAll(t, a, 4)
	if want := "hello worldsplit frame-in"; string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if !errors.Is(err, driver.ErrUnavailable) || err.Error() != "driver: sandbox unavailable: agent attach ended" {
		t.Fatalf("end: %v", err)
	}
}

func TestAttachConnKeepsStderrOutOfTheStream(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a, peer := attachPair(t)
	feed(peer, stdFrame(stdcopy.Stdout, "a"), stdFrame(stdcopy.Stderr, "boom\n"), stdFrame(stdcopy.Stdout, "b"))
	got, err := readAll(t, a, 64)
	if string(got) != "ab" {
		t.Fatalf("got %q, want %q", got, "ab")
	}
	if !errors.Is(err, driver.ErrUnavailable) || err.Error() != "driver: sandbox unavailable: agent attach ended: boom" {
		t.Fatalf("end: %v", err)
	}
	if !strings.Contains(logs.String(), `msg="agent attach stderr" container=0123456789ab stderr=boom`) {
		t.Fatalf("stderr not logged: %s", logs.String())
	}
}

func TestAttachConnEndIsStickyAndUnavailable(t *testing.T) {
	for name, chunks := range map[string][][]byte{
		"at a frame boundary": {stdFrame(stdcopy.Stdout, "x")},
		"inside a header":     {stdFrame(stdcopy.Stdout, "x"), {1, 0, 0}},
	} {
		t.Run(name, func(t *testing.T) {
			a, peer := attachPair(t)
			feed(peer, chunks...)
			got, err := readAll(t, a, 64)
			if string(got) != "x" || !errors.Is(err, driver.ErrUnavailable) || err.Error() != "driver: sandbox unavailable: agent attach ended" {
				t.Fatalf("got %q, %v", got, err)
			}
			if n, again := a.Read(make([]byte, 8)); n != 0 || again == nil || again.Error() != err.Error() {
				t.Fatalf("second Read after the end: %d, %v", n, again)
			}
		})
	}
}

func TestAttachConnStreamErrors(t *testing.T) {
	for name, c := range map[string]struct {
		chunk []byte
		want  string
	}{
		"daemon error":        {stdFrame(stdcopy.Systemerr, "daemon broke"), "agent attach ended: error from daemon in stream: daemon broke"},
		"unknown stream type": {stdFrame(7, "?"), "agent attach ended: Unrecognized input header: 7"},
	} {
		t.Run(name, func(t *testing.T) {
			a, peer := attachPair(t)
			feed(peer, stdFrame(stdcopy.Stderr, "last words"), c.chunk)
			_, err := readAll(t, a, 64)
			if !errors.Is(err, driver.ErrUnavailable) || err.Error() != "driver: sandbox unavailable: "+c.want+": last words" {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

type failingReader struct {
	data []byte
	err  error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, f.err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func TestAttachConnReadErrorIsUnavailable(t *testing.T) {
	ours, peer := net.Pipe()
	defer peer.Close()
	src := &failingReader{data: stdFrame(stdcopy.Stdout, "partial"), err: errors.New("link reset")}
	a := newAttachConn(types.HijackedResponse{Conn: ours, Reader: bufio.NewReader(src)}, "0123456789ab", "dialer link")
	defer a.Close()
	got, err := readAll(t, a, 64)
	if string(got) != "partial" || !errors.Is(err, driver.ErrUnavailable) || err.Error() != "driver: sandbox unavailable: dialer link ended: link reset" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAttachConnReadsOnlyInRead(t *testing.T) {
	a, peer := attachPair(t)
	_ = peer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := peer.Write(stdFrame(stdcopy.Stdout, "early")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the attach stream was read before Read: %v", err)
	}
	_ = peer.SetWriteDeadline(time.Time{})
	feed(peer, stdFrame(stdcopy.Stdout, "late"))
	got, _ := readAll(t, a, 64)
	if string(got) != "late" {
		t.Fatalf("got %q", got)
	}
}

func TestAttachConnClose(t *testing.T) {
	a, _ := attachPair(t)
	read := make(chan error, 1)
	go func() {
		_, err := a.Read(make([]byte, 8))
		read <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-read:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("pending Read after Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not unblock a pending Read")
	}
	if _, err := a.Read(make([]byte, 8)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Read after Close: %v", err)
	}
	if _, err := a.Write([]byte("x")); !errors.Is(err, driver.ErrUnavailable) {
		t.Fatalf("Write after Close: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAttachConnWrite(t *testing.T) {
	a, peer := attachPair(t)
	got := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 5)
		_, _ = io.ReadFull(peer, buf)
		got <- buf
	}()
	if n, err := a.Write([]byte("hello")); n != 5 || err != nil {
		t.Fatalf("Write: %d, %v", n, err)
	}
	if b := <-got; string(b) != "hello" {
		t.Fatalf("peer got %q", b)
	}
}
