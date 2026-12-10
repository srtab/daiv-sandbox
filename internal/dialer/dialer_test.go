package dialer

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

func linkClient(t *testing.T) *Client {
	t.Helper()
	c := NewClient(func(context.Context) (io.ReadWriteCloser, error) {
		a, b := net.Pipe()
		go ServeLink(b, 2*time.Second)
		return a, nil
	})
	t.Cleanup(func() { c.Close() })
	return c
}

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func TestDialEcho(t *testing.T) {
	conn, err := linkClient(t).Dial(context.Background(), echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("got %q, %v", buf, err)
	}
}

func TestDialHalfClose(t *testing.T) {
	conn, err := linkClient(t).Dial(context.Background(), echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("abc"))
	conn.(interface{ CloseWrite() error }).CloseWrite()
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "abc" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestDialRefused(t *testing.T) {
	cl := linkClient(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, err := cl.Dial(context.Background(), addr)
	if err == nil || !strings.Contains(err.Error(), "ERR") {
		t.Fatalf("want ERR error, got %v", err)
	}
}

func TestInvalidTargets(t *testing.T) {
	cl := linkClient(t)
	for _, target := range []string{"nohost", "host:0", "host:65536", "host:abc", ":80"} {
		if _, err := cl.Dial(context.Background(), target); err == nil || !strings.Contains(err.Error(), "ERR") {
			t.Errorf("%q: want ERR, got %v", target, err)
		}
	}
}

func rawRequest(t *testing.T, n int) string {
	t.Helper()
	a, b := net.Pipe()
	go ServeLink(b, 2*time.Second)
	sess, err := wire.ClientSession(a)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	st.Write([]byte(strings.Repeat("a", n-3) + ":80\n"))
	st.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, _ := io.ReadAll(st)
	return string(got)
}

func TestRequestTooLong(t *testing.T) {
	if got := rawRequest(t, 513); got != "" {
		t.Fatalf("513-byte line: want silent close, got %q", got)
	}
	if got := rawRequest(t, 600); got != "" {
		t.Fatalf("600-byte line: want silent close, got %q", got)
	}
	if got := rawRequest(t, 512); !strings.HasPrefix(got, "ERR ") {
		t.Fatalf("512-byte line: want ERR reply (accepted, dial fails), got %q", got)
	}
}

func TestLongErrorStillReportsERR(t *testing.T) {
	_, err := linkClient(t).Dial(context.Background(), strings.Repeat("a", 509)+":80")
	if err == nil || !strings.Contains(err.Error(), "ERR") || strings.Contains(err.Error(), "too long") {
		t.Fatalf("got %v", err)
	}
}

func TestDialHonoursContext(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go func() {
		sess, err := wire.ServerSession(b)
		if err != nil {
			return
		}
		st, err := sess.AcceptStream()
		if err == nil {
			io.Copy(io.Discard, st)
		}
	}()
	cl := NewClient(func(context.Context) (io.ReadWriteCloser, error) { return a, nil })
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cl.Dial(ctx, "example.com:80"); err == nil {
		t.Fatal("want error")
	}
	if time.Since(start) > time.Second {
		t.Fatal("did not honour ctx")
	}
}
