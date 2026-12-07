package agent

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

func dialSession(t *testing.T) *yamux.Session {
	t.Helper()
	node, agentEnd := net.Pipe()
	go func() { _ = newAgent(t).ServeAttach(agentEnd) }()
	return clientOn(t, node)
}

func echoListener(t *testing.T, addr string) int {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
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
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func assertEcho(t *testing.T, s *yamux.Session, port int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := wire.Open(ctx, s, wire.OpDial, wire.DialArgs{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(st, got); err != nil || string(got) != "hello" {
		t.Fatalf("echo = %q, %v", got, err)
	}
}

func TestDialReachesLoopback(t *testing.T) {
	assertEcho(t, dialSession(t), echoListener(t, "127.0.0.1:0"))
}

func TestDialFallsBackToIPv6(t *testing.T) {
	assertEcho(t, dialSession(t), echoListener(t, "[::1]:0"))
}

func TestDialRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	_, err = wire.Open(context.Background(), dialSession(t), wire.OpDial, wire.DialArgs{Port: port})
	assertCode(t, err, wire.CodeRefused)
}

func TestDialBadPort(t *testing.T) {
	s := dialSession(t)
	for _, port := range []int{0, 70000} {
		t.Run(strconv.Itoa(port), func(t *testing.T) {
			_, err := wire.Open(context.Background(), s, wire.OpDial, wire.DialArgs{Port: port})
			assertCode(t, err, wire.CodeBadRequest)
		})
	}
}

func assertCode(t *testing.T, err error, code string) {
	t.Helper()
	re, ok := err.(*wire.RemoteError)
	if !ok || re.Code != code {
		t.Fatalf("err = %v, want RemoteError %s", err, code)
	}
}
