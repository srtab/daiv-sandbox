package dialer

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startServer(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "d")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go Serve(ln, 2*time.Second)
	return sock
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
	sock := startServer(t)
	conn, err := Dial(context.Background(), sock, echoServer(t))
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
	sock := startServer(t)
	conn, err := Dial(context.Background(), sock, echoServer(t))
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
	sock := startServer(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, err := Dial(context.Background(), sock, addr)
	if err == nil || !strings.Contains(err.Error(), "ERR") {
		t.Fatalf("want ERR error, got %v", err)
	}
}

func TestInvalidTargets(t *testing.T) {
	sock := startServer(t)
	for _, target := range []string{"nohost", "host:0", "host:65536", "host:abc", ":80"} {
		if _, err := Dial(context.Background(), sock, target); err == nil || !strings.Contains(err.Error(), "ERR") {
			t.Errorf("%q: want ERR, got %v", target, err)
		}
	}
}

func rawRequest(t *testing.T, sock string, n int) string {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte(strings.Repeat("a", n-3) + ":80\n"))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, _ := io.ReadAll(c)
	return string(got)
}

func TestRequestTooLong(t *testing.T) {
	sock := startServer(t)
	if got := rawRequest(t, sock, 513); got != "" {
		t.Fatalf("513-byte line: want silent close, got %q", got)
	}
	if got := rawRequest(t, sock, 600); got != "" {
		t.Fatalf("600-byte line: want silent close, got %q", got)
	}
	if got := rawRequest(t, sock, 512); !strings.HasPrefix(got, "ERR ") {
		t.Fatalf("512-byte line: want ERR reply (accepted, dial fails), got %q", got)
	}
}

func TestLongErrorStillReportsERR(t *testing.T) {
	sock := startServer(t)
	_, err := Dial(context.Background(), sock, strings.Repeat("a", 509)+":80")
	if err == nil || !strings.Contains(err.Error(), "ERR") || strings.Contains(err.Error(), "too long") {
		t.Fatalf("got %v", err)
	}
}

func TestDialHonoursContext(t *testing.T) {
	dir, _ := os.MkdirTemp("", "d")
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s.sock")
	ln, _ := net.Listen("unix", sock)
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			io.Copy(io.Discard, c)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Dial(ctx, sock, "example.com:80"); err == nil {
		t.Fatal("want error")
	}
	if time.Since(start) > time.Second {
		t.Fatal("did not honour ctx")
	}
}
