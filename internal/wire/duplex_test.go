package wire

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func duplexPair(t *testing.T, closeTimeout time.Duration) (a, b *Duplex) {
	t.Helper()
	near, far := net.Pipe()
	cfg := NodeConfig(DefaultKeepAlive, DefaultWriteTimeout)
	cfg.StreamCloseTimeout = closeTimeout
	cli, err := ClientSessionWith(near, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ServerSession(far)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close(); srv.Close() })
	acc := make(chan *yamux.Stream, 1)
	go func() {
		st, _ := srv.AcceptStream()
		acc <- st
	}()
	st, err := cli.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	return NewDuplex(st), NewDuplex(<-acc)
}

func TestDuplexOutlivesTheStreamCloseTimeout(t *testing.T) {
	a, b := duplexPair(t, 50*time.Millisecond)
	if err := a.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("read after the other side's end = %d, %v", n, err)
	}
	time.Sleep(300 * time.Millisecond)
	late := bytes.Repeat([]byte("late"), 50_000)
	go func() {
		_, _ = b.Write(late)
		_ = b.CloseWrite()
	}()
	if got, err := io.ReadAll(a); err != nil || !bytes.Equal(got, late) {
		t.Fatalf("read %d of %d bytes, %v", len(got), len(late), err)
	}
}

func TestDuplexTellsACloseFromAnEnd(t *testing.T) {
	a, b := duplexPair(t, time.Minute)
	if _, err := a.Write([]byte("part")); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if got, err := io.ReadAll(b); string(got) != "part" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %q, %v", got, err)
	}
}
