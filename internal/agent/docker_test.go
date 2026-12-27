package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

func startDockerAgent(t *testing.T, cfg Config) (*Agent, *yamux.Session) {
	t.Helper()
	base := newAgent(t).cfg
	cfg.SocketDir, cfg.WorkspaceRoot, cfg.EgressListen = base.SocketDir, base.WorkspaceRoot, base.EgressListen
	a := New(cfg)
	startAgent(t, a)
	s := pipeAttach(t, a)
	eventually(t, "the link is attached", func() bool { return a.newestAttach() != nil })
	return a, s
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// dialReply connects to a forwarded port and returns what the fake node answers with.
func dialReply(port int) string {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return ""
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	b, _ := io.ReadAll(c)
	return string(b)
}

// fakeEngineNode answers a sandbox agent's streams as the node and the session's engine do.
type fakeEngineNode struct {
	mu      sync.Mutex
	ports   []int
	binding int // the host port of every container, 0 for none
	starts  int
	removed int
	stream  *wire.Duplex
	seq     uint64
}

func (n *fakeEngineNode) publish(ports ...int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ports = ports
	if n.stream != nil {
		_ = wire.WriteMsg(n.stream, wire.DockerPorts{Ports: ports, Seq: n.seq})
	}
}

func (n *fakeEngineNode) serve(s *yamux.Session) {
	for {
		st, err := s.AcceptStream()
		if err != nil {
			return
		}
		go func() {
			defer st.Close()
			var req wire.Request
			if wire.ReadMsg(st, &req) != nil || wire.Reply(st, nil, nil) != nil {
				return
			}
			d := wire.NewDuplex(st)
			//exhaustive:ignore
			switch req.Op {
			case wire.OpDockerPorts:
				n.servePorts(d)
			case wire.OpDockerDial:
				fmt.Fprintf(d, "%s", req.Args)
				_ = d.CloseWrite()
				_, _ = io.Copy(io.Discard, d)
			case wire.OpDocker:
				n.serveDocker(d)
			}
		}()
	}
}

func (n *fakeEngineNode) servePorts(d *wire.Duplex) {
	n.mu.Lock()
	n.stream = d
	_ = wire.WriteMsg(d, wire.DockerPorts{Ports: n.ports})
	n.mu.Unlock()
	for {
		var s wire.DockerPortsSync
		if wire.ReadMsg(d, &s) != nil {
			return
		}
		n.mu.Lock()
		n.seq = s.Seq
		_ = wire.WriteMsg(d, wire.DockerPorts{Ports: n.ports, Seq: s.Seq})
		n.mu.Unlock()
	}
}

// serveDocker publishes a container's port on its start, without telling the port stream, as a late event would.
func (n *fakeEngineNode) serveDocker(d *wire.Duplex) {
	br := bufio.NewReader(d)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			_ = d.CloseWrite()
			return
		}
		n.mu.Lock()
		if strings.HasSuffix(req.URL.Path, "/json") {
			bindings := "{}"
			if n.binding != 0 {
				bindings = fmt.Sprintf(`{"80/tcp":[{"HostPort":"%d"}],"53/udp":[{"HostPort":"1"}]}`, n.binding)
			}
			fmt.Fprintf(d, "HTTP/1.0 200 OK\r\n\r\n"+`{"State":{"Running":false},"HostConfig":{"AutoRemove":true,"NetworkMode":"bridge","PortBindings":%s}}`, bindings)
			_ = d.CloseWrite()
		} else if req.Method == http.MethodDelete {
			n.removed++
			fmt.Fprint(d, "HTTP/1.0 204 No Content\r\n\r\n")
			_ = d.CloseWrite()
		} else {
			n.starts++
			n.ports = []int{n.binding}
			fmt.Fprint(d, "HTTP/1.1 204 No Content\r\n\r\n")
		}
		n.mu.Unlock()
	}
}

func (n *fakeEngineNode) started() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.starts
}

func dockerClient(a *Agent) *http.Client {
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(a.cfg.SocketDir, DockerSocketName))
	}}}
}

func startContainer(t *testing.T, c *http.Client) (int, string) {
	t.Helper()
	resp, err := c.Post("http://docker/v1.51/containers/web_1/start", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func portReply(p int) string { return fmt.Sprintf(`{"port":%d}`, p) }

func TestPublishedPortsAreForwarded(t *testing.T) {
	_, s := startDockerAgent(t, Config{Docker: true})
	one, two := freePort(t), freePort(t)
	n := &fakeEngineNode{ports: []int{one, two}}
	go n.serve(s)
	eventually(t, "both ports answer", func() bool { return dialReply(one) == portReply(one) && dialReply(two) == portReply(two) })
	n.publish(two)
	eventually(t, "an unpublished port closes", func() bool { return dialReply(one) == "" })
	if got := dialReply(two); got != portReply(two) {
		t.Fatalf("the port still published answers %q", got)
	}
}

func TestPortIsOpenWhenAStartReturns(t *testing.T) {
	a, s := startDockerAgent(t, Config{Docker: true})
	n := &fakeEngineNode{}
	go n.serve(s)
	eventually(t, "the ports are followed", func() bool { a.ports.mu.Lock(); defer a.ports.mu.Unlock(); return a.ports.stream != nil })
	c := dockerClient(a)
	for range 5 {
		p := freePort(t)
		n.mu.Lock()
		n.binding = p
		n.mu.Unlock()
		if code, body := startContainer(t, c); code != http.StatusNoContent {
			t.Fatalf("start = %d %s", code, body)
		}
		if got := dialReply(p); got != portReply(p) {
			t.Fatalf("right after the start the port answers %q", got)
		}
	}
}

func TestStartWithoutPortsDoesNotWaitForThem(t *testing.T) {
	a, s := startDockerAgent(t, Config{Docker: true})
	n := &fakeEngineNode{}
	go n.serve(s)
	eventually(t, "the ports are followed", func() bool { a.ports.mu.Lock(); defer a.ports.mu.Unlock(); return a.ports.stream != nil })
	if code, body := startContainer(t, dockerClient(a)); code != http.StatusNoContent {
		t.Fatalf("start = %d %s", code, body)
	}
	a.ports.mu.Lock()
	defer a.ports.mu.Unlock()
	if a.ports.asked != 0 {
		t.Error("the start waited for the published ports")
	}
}

func TestStartFailsOnAPortTakenInTheSandbox(t *testing.T) {
	a, s := startDockerAgent(t, Config{Docker: true})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := ln.Addr().(*net.TCPAddr).Port
	n := &fakeEngineNode{binding: p}
	go n.serve(s)
	c := dockerClient(a)
	code, body := startContainer(t, c)
	if code != http.StatusInternalServerError || !strings.Contains(body, "address already in use") || n.started() != 0 {
		t.Fatalf("start = %d %s, after %d starts", code, body, n.started())
	}
	n.mu.Lock()
	if n.removed != 1 {
		t.Errorf("a --rm container was removed %d times; the docker CLI waits for that", n.removed)
	}
	n.mu.Unlock()
	ln.Close()
	if code, body := startContainer(t, c); code != http.StatusNoContent || dialReply(p) != portReply(p) {
		t.Fatalf("start on the freed port = %d %s", code, body)
	}
}

func TestPortOpensOnceItIsFree(t *testing.T) {
	_, s := startDockerAgent(t, Config{Docker: true})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p, other := ln.Addr().(*net.TCPAddr).Port, freePort(t)
	n := &fakeEngineNode{ports: []int{p, other}}
	go n.serve(s)
	eventually(t, "the free port answers", func() bool { return dialReply(other) == portReply(other) })
	ln.Close()
	eventually(t, "the freed port answers", func() bool { return dialReply(p) == portReply(p) })
}

func TestConnectionsWaitForASlot(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go accept(ctx, ln, slots, true, func(c net.Conn) { fmt.Fprint(c, "served"); c.Close() })
	time.AfterFunc(200*time.Millisecond, func() { <-slots })
	if got := dialReply(ln.Addr().(*net.TCPAddr).Port); got != "served" {
		t.Fatalf("a connection over the limit got %q", got)
	}
}

type fakeDockerd struct {
	mu     sync.Mutex
	ports  []int
	events chan struct{}
}

func (d *fakeDockerd) publish(ports ...int) {
	d.mu.Lock()
	d.ports = ports
	d.mu.Unlock()
	d.events <- struct{}{}
}

func (d *fakeDockerd) serve(t *testing.T, sock string) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "OK") })
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		items := []string{`{"Ports":[{"PrivatePort":53,"PublicPort":53,"Type":"udp"},{"PrivatePort":80,"Type":"tcp"}]}`}
		for _, p := range d.ports {
			// Docker lists a published port once for IPv4 and once for IPv6.
			items = append(items, fmt.Sprintf(`{"Ports":[{"PublicPort":%d,"Type":"tcp"},{"PublicPort":%d,"Type":"tcp"}]}`, p, p))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		var f map[string][]string
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f); err != nil || !slices.Contains(f["type"], "network") || !slices.Contains(f["event"], "connect") {
			t.Errorf("event filters %v, %v", f, err)
		}
		w.(http.Flusher).Flush()
		for {
			select {
			case <-d.events:
				_, _ = io.WriteString(w, `{"Type":"container"}`+"\n")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
}

func TestEngineReportsPublishedPorts(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	d := &fakeDockerd{events: make(chan struct{})}
	d.serve(t, sock)
	_, node := startDockerAgent(t, Config{EngineSocket: sock})
	st, err := wire.Open(ctx10s(t), node, wire.OpDockerPorts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	ports := wire.NewDuplex(st)
	next := func(want ...int) {
		t.Helper()
		var u wire.DockerPorts
		if err := wire.ReadMsg(ports, &u); err != nil || !slices.Equal(u.Ports, want) {
			t.Fatalf("ports %v, %v; want %v", u.Ports, err, want)
		}
	}
	next()
	d.publish(8080, 5432)
	next(5432, 8080)
	d.publish(5432, 8080)
	d.publish(8080)
	next(8080)
	if err := wire.WriteMsg(ports, wire.DockerPortsSync{Seq: 7}); err != nil {
		t.Fatal(err)
	}
	var u wire.DockerPorts
	if err := wire.ReadMsg(ports, &u); err != nil || u.Seq != 7 || !slices.Equal(u.Ports, []int{8080}) {
		t.Fatalf("after a sync: %+v, %v", u, err)
	}
}

func TestDockerConnectionWaitsForTheEngine(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	_, node := startDockerAgent(t, Config{EngineSocket: sock})
	time.AfterFunc(300*time.Millisecond, func() { (&fakeDockerd{}).serve(t, sock) })
	st, err := wire.Open(ctx10s(t), node, wire.OpDocker, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	d := wire.NewDuplex(st)
	fmt.Fprint(d, "GET /_ping HTTP/1.0\r\n\r\n")
	if b, _ := io.ReadAll(d); !strings.HasSuffix(string(b), "OK") {
		t.Fatalf("ping = %q", b)
	}
}

func TestEngineExitStopsTheAgent(t *testing.T) {
	if err := runEngine(context.Background(), []string{"sh", "-c", "exit 3"}); err == nil || !strings.Contains(err.Error(), "status 3") {
		t.Fatalf("a failed engine returned %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if err := runEngine(ctx, []string{"sleep", "60"}); err != nil {
		t.Fatalf("a stopped engine returned %v", err)
	}
}
