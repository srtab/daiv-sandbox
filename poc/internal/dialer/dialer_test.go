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

func TestRequestTooLong(t *testing.T) {
	sock := startServer(t)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte(strings.Repeat("a", 600) + ":80\n"))
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, _ := io.ReadAll(c)
	if strings.HasPrefix(string(got), "OK") {
		t.Fatalf("dialed: %q", got)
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
