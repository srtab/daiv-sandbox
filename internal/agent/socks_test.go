package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"localhost": true, "LOCALHOST.": true, "a.localhost": true, "127.0.0.1": true, "127.8.8.8": true,
		"::1": true, "example.com": false, "10.0.0.1": false, "localhost.example": false,
	}
	for host, want := range cases {
		if got := isLoopback(host); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestReadConnectReply(t *testing.T) {
	for _, tc := range []struct {
		reply string
		code  int
	}{
		{"HTTP/1.1 200 Connection established\r\nVia: mitmproxy\r\n\r\n", 200},
		{"HTTP/1.1 200\r\n\r\n", 200},
		{"HTTP/1.0 407 Proxy Authentication Required\r\n\r\n", 407},
		{"garbage\r\n\r\n", 0},
		{"HTTP/1.1 2000 Too Long\r\n\r\n", 0},
		{"SSH-2.0 200 x\r\n\r\n", 0},
		{"HTTP/1.1 200 OK\r\n", 0},
	} {
		code, err := readReplyHead(bufio.NewReader(strings.NewReader(tc.reply)))
		if tc.code == 0 {
			if err == nil {
				t.Errorf("%q: got code %d, want an error", tc.reply, code)
			}
			continue
		}
		if err != nil || code != tc.code {
			t.Errorf("%q: got code %d, err %v; want %d", tc.reply, code, err, tc.code)
		}
	}
}

func startSocks(t *testing.T, a *Agent) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); ln.Close() })
	go accept(ctx, ln, a.egressSlots, false, a.serveSocks)
	return ln.Addr().String()
}

func socksRequest(t *testing.T, addr string, cmd byte, atyp byte, dest []byte, port uint16) (net.Conn, byte) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(c, greeting); err != nil || greeting[0] != 5 || greeting[1] != 0 {
		t.Fatalf("greeting = %v, %v", greeting, err)
	}
	req := append([]byte{5, cmd, 0, atyp}, dest...)
	req = binary.BigEndian.AppendUint16(req, port)
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatalf("reading reply: %v", err)
	}
	return c, reply[1]
}

func socksConnectName(t *testing.T, addr, host string, port uint16) (net.Conn, byte) {
	t.Helper()
	return socksRequest(t, addr, 1, socksAtypDomain, append([]byte{byte(len(host))}, host...), port)
}

type fakeNode struct {
	ops chan wire.Request
}

func startNode(t *testing.T, a *Agent, handle func(req wire.Request, st *yamux.Stream)) *fakeNode {
	t.Helper()
	sess := pipeAttach(t, a)
	n := &fakeNode{ops: make(chan wire.Request, 8)}
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				var req wire.Request
				if err := wire.ReadMsg(st, &req); err != nil {
					return
				}
				n.ops <- req
				handle(req, st)
			}()
		}
	}()
	waitForAttach(t, a)
	return n
}

func waitForAttach(t *testing.T, a *Agent) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for a.newestAttach() == nil {
		if time.Now().After(deadline) {
			t.Fatal("agent never registered the attach")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func browserAgent(t *testing.T) *Agent {
	t.Helper()
	a := newAgent(t)
	return New(Config{SocketDir: a.cfg.SocketDir, WorkspaceRoot: a.cfg.WorkspaceRoot, Browser: true})
}

func TestSocksLoopbackReachesNode(t *testing.T) {
	a := browserAgent(t)
	n := startNode(t, a, func(req wire.Request, st *yamux.Stream) {
		_ = wire.Reply(st, nil, nil)
		_, _ = io.Copy(st, st)
	})
	c, code := socksConnectName(t, startSocks(t, a), "localhost", 8080)
	if code != socksSucceeded {
		t.Fatalf("reply %d, want 0", code)
	}
	req := <-n.ops
	if req.Op != wire.OpLoopback || string(req.Args) != `{"port":8080}` {
		t.Fatalf("node saw %s %s", req.Op, req.Args)
	}
	_, _ = c.Write([]byte("ping"))
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Fatalf("echo = %q, %v", got, err)
	}
}

func TestSocksLoopbackRefused(t *testing.T) {
	a := browserAgent(t)
	startNode(t, a, func(req wire.Request, st *yamux.Stream) {
		_ = wire.Reply(st, nil, &wire.RemoteError{Code: wire.CodeRefused, Message: "nope"})
	})
	_, code := socksConnectName(t, startSocks(t, a), "127.0.0.1", 9)
	if code != socksRefused {
		t.Fatalf("reply %d, want %d", code, socksRefused)
	}
}

func TestSocksEgressConnect(t *testing.T) {
	a := browserAgent(t)
	lines := make(chan string, 1)
	startNode(t, a, func(req wire.Request, st *yamux.Stream) {
		br := bufio.NewReader(st)
		line, _ := br.ReadString('\n')
		lines <- strings.TrimSpace(line)
		_, _ = br.ReadString('\n')
		_, _ = br.ReadString('\n')
		_, _ = st.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\nEXTRA"))
		_, _ = io.Copy(st, br)
	})
	c, code := socksConnectName(t, startSocks(t, a), "example.com", 443)
	if code != socksSucceeded {
		t.Fatalf("reply %d, want 0", code)
	}
	if got := <-lines; got != "CONNECT example.com:443 HTTP/1.1" {
		t.Fatalf("node saw %q", got)
	}
	extra := make([]byte, 5)
	if _, err := io.ReadFull(c, extra); err != nil || string(extra) != "EXTRA" {
		t.Fatalf("extra = %q, %v", extra, err)
	}
	_, _ = c.Write([]byte("tls"))
	echo := make([]byte, 3)
	if _, err := io.ReadFull(c, echo); err != nil || string(echo) != "tls" {
		t.Fatalf("echo = %q, %v", echo, err)
	}
}

func TestSocksEgressDenied(t *testing.T) {
	a := browserAgent(t)
	startNode(t, a, func(req wire.Request, st *yamux.Stream) {
		br := bufio.NewReader(st)
		for range 3 {
			_, _ = br.ReadString('\n')
		}
		_, _ = st.Write([]byte("HTTP/1.1 403 Forbidden\r\n\r\n"))
	})
	_, code := socksConnectName(t, startSocks(t, a), "example.com", 443)
	if code != socksNotAllowed {
		t.Fatalf("reply %d, want %d", code, socksNotAllowed)
	}
}

func TestSocksNoAttach(t *testing.T) {
	_, code := socksConnectName(t, startSocks(t, browserAgent(t)), "example.com", 443)
	if code != socksGeneralFail {
		t.Fatalf("reply %d, want %d", code, socksGeneralFail)
	}
}

func TestSocksRejectsNonConnect(t *testing.T) {
	_, code := socksRequest(t, startSocks(t, browserAgent(t)), 2, socksAtypIPv4, []byte{1, 2, 3, 4}, 80)
	if code != socksCmdNotSupport {
		t.Fatalf("reply %d, want %d", code, socksCmdNotSupport)
	}
}

func TestSocksRejectsBadDomain(t *testing.T) {
	a := browserAgent(t)
	n := startNode(t, a, func(wire.Request, *yamux.Stream) {})
	addr := startSocks(t, a)
	for _, host := range []string{"a\r\nb", "a b"} {
		if _, code := socksConnectName(t, addr, host, 80); code != socksGeneralFail {
			t.Errorf("%q: reply %d, want %d", host, code, socksGeneralFail)
		}
	}
	select {
	case req := <-n.ops:
		t.Fatalf("node saw %s", req.Op)
	default:
	}
}

func TestBrowserModeServesOnlyPingAndDial(t *testing.T) {
	sess := pipeAttach(t, browserAgent(t))
	var out wire.PingResult
	if err := wire.Call(context.Background(), sess, wire.OpPing, nil, &out); err != nil {
		t.Fatalf("ping: %v", err)
	}
	err := wire.Call(context.Background(), sess, wire.OpFsLs, nil, nil)
	var re *wire.RemoteError
	if !errors.As(err, &re) || re.Code != wire.CodeUnknownOp {
		t.Fatalf("fs.ls err = %v, want unknown_op", err)
	}
}
