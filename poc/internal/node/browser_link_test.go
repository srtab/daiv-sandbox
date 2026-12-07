package node

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/driver"
	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const (
	socksOK         = 0x00
	socksNotAllowed = 0x02
	socksRefused    = 0x05
)

// startFakeBrowser creates and starts the session's browser and links to it; it returns the
// browser's container id and its SOCKS address.
func startFakeBrowser(t *testing.T, m *Manager, f *fakeDriver, id string) (string, string) {
	t.Helper()
	ctx := testCtx(t)
	bid, err := f.CreateBrowser(ctx, driver.BrowserSpec{Image: "browser:test", Node: m.cfg.Node, SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.StartBrowser(ctx, bid); err != nil {
		t.Fatal(err)
	}
	if err := m.waitBrowserAgent(ctx, id, bid); err != nil {
		t.Fatalf("waitBrowserAgent: %v", err)
	}
	return bid, f.container(bid).egress
}

// socksConnect sends a SOCKS5 CONNECT for host:port, as Chromium does, and returns the reply code.
func socksConnect(t *testing.T, addr, host string, port int) (*net.TCPConn, byte) {
	t.Helper()
	var c net.Conn
	var err error
	for deadline := time.Now().Add(5 * time.Second); ; {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SOCKS listener %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	req := append([]byte{5, 1, 0, 5, 1, 0, 3, byte(len(host))}, host...)
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 12)
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatalf("SOCKS reply for %s:%d: %v", host, port, err)
	}
	return c.(*net.TCPConn), reply[3]
}

// echoListener echoes each connection until EOF, then half-closes it.
func echoListener(t *testing.T, addr string) (int, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listening on %s: %v", addr, err)
	}
	t.Cleanup(func() { ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
				_ = c.(*net.TCPConn).CloseWrite()
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, &accepted
}

func authEcho(t *testing.T) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "auth=%q", r.Header.Get("Authorization"))
	}))
	t.Cleanup(up.Close)
	return up.Listener.Addr().String()
}

func injectPolicy(token string) *api.EgressConfigRequest {
	secret := "tok"
	return &api.EgressConfigRequest{
		Policy:  api.EgressPolicy{Default: "deny", Rules: []api.EgressRule{{Host: "upstream.poc.test", Inject: &secret}}},
		Secrets: map[string]api.EgressSecret{secret: {Header: "Authorization", Value: token}},
	}
}

// browserGet sends a plain-http request through the browser's SOCKS proxy, as a page would.
func browserGet(t *testing.T, socks, header string) string {
	t.Helper()
	c, code := socksConnect(t, socks, "upstream.poc.test", 80)
	if code != socksOK {
		t.Fatalf("SOCKS CONNECT upstream.poc.test:80 = %#x", code)
	}
	fmt.Fprintf(c, "GET /hello HTTP/1.1\r\nHost: upstream.poc.test\r\n%sConnection: close\r\n\r\n", header)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("response through the browser: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("response through the browser: %d %q, %v", resp.StatusCode, body, err)
	}
	return string(body)
}

func waitClosed(t *testing.T, l *link) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !l.closed(); {
		if time.Now().After(deadline) {
			t.Fatal("link still open")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBrowserLoopbackReachesSandbox(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	_, socks := startFakeBrowser(t, m, f, id)
	port, _ := echoListener(t, "127.0.0.1:0")

	c, code := socksConnect(t, socks, "localhost", port)
	if code != socksOK {
		t.Fatalf("SOCKS CONNECT localhost:%d = %#x, want %#x", port, code, socksOK)
	}
	if _, err := io.WriteString(c, "hello from the page"); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "hello from the page" {
		t.Fatalf("echo through the sandbox = %q, %v", got, err)
	}
}

func TestBrowserLoopbackToEgressPortRefused(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	ctx := testCtx(t)
	id, cid := create(t, m, api.StartSessionRequest{})
	_, socks := startFakeBrowser(t, m, f, id)
	_, hits := echoListener(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(sandboxEgressPort)))

	for _, host := range []string{"localhost", "127.0.0.1", "app.localhost"} {
		if _, code := socksConnect(t, socks, host, sandboxEgressPort); code != socksRefused {
			t.Errorf("SOCKS CONNECT %s:%d = %#x, want %#x", host, sandboxEgressPort, code, socksRefused)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a page reached the sandbox's egress port %d times", n)
	}

	l, err := m.link(ctx, id, cid)
	if err != nil {
		t.Fatal(err)
	}
	st, err := wire.Open(ctx, l.sess, wire.OpDial, wire.DialArgs{Port: sandboxEgressPort})
	if err != nil {
		t.Fatalf("the sandbox's own dial to the port failed, so the refusal proves nothing: %v", err)
	}
	st.Close()
}

func TestBrowserLoopbackNothingListening(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	ctx := testCtx(t)
	id, cid := create(t, m, api.StartSessionRequest{})
	_, socks := startFakeBrowser(t, m, f, id)
	_, port, _ := net.SplitHostPort(freeAddr(t))
	p, _ := strconv.Atoi(port)

	if _, code := socksConnect(t, socks, "localhost", p); code != socksRefused {
		t.Fatalf("SOCKS CONNECT localhost:%d with nothing listening = %#x, want %#x", p, code, socksRefused)
	}

	listening, _ := echoListener(t, "127.0.0.1:0")
	if err := m.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, code := socksConnect(t, socks, "localhost", listening); code != socksRefused {
		t.Fatalf("SOCKS CONNECT localhost:%d to a stopped sandbox = %#x, want %#x", listening, code, socksRefused)
	}
	if st, err := f.Inspect(ctx, cid); err != nil || st.Running {
		t.Fatalf("sandbox after a page's loopback request: %+v, %v; want it left stopped", st, err)
	}
}

func TestBrowserEgressIsMarked(t *testing.T) {
	rig := newEgressRig(t, authEcho(t))
	id, cid := create(t, rig.m, api.StartSessionRequest{Egress: injectPolicy("Bearer one")})
	_, socks := startFakeBrowser(t, rig.m, rig.f, id)

	if got := browserGet(t, socks, ""); got != `auth=""` {
		t.Fatalf("plain http from the browser: upstream saw %s, want no credential", got)
	}
	if code, got := sandboxGet(t, rig.f.container(cid).egress, "http://upstream.poc.test/hello"); code != 200 || got != `auth="Bearer one"` {
		t.Fatalf("plain http from the sandbox: %d, upstream saw %s", code, got)
	}
}

func TestBrowserEgressWithoutPolicyNotAllowed(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	noProxy, f := newTestManager(t, testConfig())
	for name, tc := range map[string]struct {
		m *Manager
		f *fakeDriver
	}{"no policy": {rig.m, rig.f}, "no proxy": {noProxy, f}} {
		t.Run(name, func(t *testing.T) {
			id, _ := create(t, tc.m, api.StartSessionRequest{})
			_, socks := startFakeBrowser(t, tc.m, tc.f, id)
			if _, code := socksConnect(t, socks, "example.com", 443); code != socksNotAllowed {
				t.Fatalf("SOCKS CONNECT example.com:443 = %#x, want %#x", code, socksNotAllowed)
			}
		})
	}
}

func TestBrowserEgressFollowsPolicyRefresh(t *testing.T) {
	rig := newEgressRig(t, authEcho(t))
	id, _ := create(t, rig.m, api.StartSessionRequest{Egress: injectPolicy("Bearer one")})
	_, socks := startFakeBrowser(t, rig.m, rig.f, id)

	const typed = "Sec-Fetch-Site: none\r\n"
	if got := browserGet(t, socks, typed); got != `auth="Bearer one"` {
		t.Fatalf("before the refresh: upstream saw %s", got)
	}
	if err := rig.m.SetEgress(testCtx(t), id, *injectPolicy("Bearer two")); err != nil {
		t.Fatal(err)
	}
	if got := browserGet(t, socks, typed); got != `auth="Bearer two"` {
		t.Fatalf("after the refresh: upstream saw %s", got)
	}
}

func TestBrowserReattachesOnDemand(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	ctx := testCtx(t)
	id, _ := create(t, m, api.StartSessionRequest{})
	if _, err := m.browserLink(ctx, id); !errors.Is(err, ErrBrowserNotRunning) {
		t.Fatalf("browserLink without a browser = %v, want ErrBrowserNotRunning", err)
	}
	if _, err := m.browserLink(ctx, "node-b."+randomContainerID()); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("browserLink for another node's session = %v, want ErrSessionNotFound", err)
	}
	bid, socks := startFakeBrowser(t, m, f, id)
	sandbox := m.current(id)
	first, err := m.browserLink(ctx, id)
	if err != nil || first != m.current(browserKey(id)) || first == sandbox {
		t.Fatalf("browserLink = %p, %v; want the browser's own link", first, err)
	}

	before := attaches(f)
	f.drop(bid)
	waitClosed(t, first)
	again, err := m.browserLink(ctx, id)
	if err != nil || again == first || again.closed() {
		t.Fatalf("browserLink after a drop = %p, %v; want a new link", again, err)
	}
	if n := attaches(f) - before; n != 1 {
		t.Fatalf("%d attaches after a drop, want 1", n)
	}
	if m.current(id) != sandbox {
		t.Fatal("re-attaching to the browser replaced the sandbox's link")
	}
	port, _ := echoListener(t, "127.0.0.1:0")
	c, code := socksConnect(t, socks, "localhost", port)
	if code != socksOK {
		t.Fatalf("SOCKS CONNECT after re-attaching = %#x", code)
	}
	if _, err := io.WriteString(c, "x"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	if _, err := io.ReadFull(c, buf); err != nil || buf[0] != 'x' {
		t.Fatalf("echo after re-attaching = %q, %v", buf, err)
	}

	if err := f.StopBrowser(ctx, bid, 0); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, again)
	if _, err := m.browserLink(ctx, id); !errors.Is(err, ErrBrowserNotRunning) {
		t.Fatalf("browserLink to a stopped browser = %v, want ErrBrowserNotRunning", err)
	}
}
