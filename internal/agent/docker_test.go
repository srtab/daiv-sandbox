package agent

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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
	dir, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SocketDir, cfg.WorkspaceRoot, cfg.EgressListen = dir, t.TempDir(), "127.0.0.1:0"
	a := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := a.Run(ctx); err != nil {
			t.Errorf("agent: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done; os.RemoveAll(dir) })
	<-a.ready
	nodeEnd, agentEnd := net.Pipe()
	go func() { _ = a.ServeAttach(agentEnd) }()
	s, err := wire.ClientSession(nodeEnd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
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

func TestPublishedPortsAreForwarded(t *testing.T) {
	_, node := startDockerAgent(t, Config{Docker: true})
	updates := make(chan []int, 4)
	go func() {
		for {
			st, err := node.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				var req wire.Request
				if wire.ReadMsg(st, &req) != nil || wire.Reply(st, nil, nil) != nil {
					return
				}
				switch req.Op {
				case wire.OpDockerPorts:
					for ports := range updates {
						_ = wire.WriteMsg(st, wire.DockerPorts{Ports: ports})
					}
				case wire.OpDockerDial:
					fmt.Fprintf(st, "%s", req.Args)
				}
			}()
		}
	}()
	one, two := freePort(t), freePort(t)
	reply := func(p int) string { return fmt.Sprintf(`{"port":%d}`, p) }

	updates <- []int{one, two}
	eventually(t, "both ports answer", func() bool { return dialReply(one) == reply(one) && dialReply(two) == reply(two) })
	updates <- []int{two}
	eventually(t, "an unpublished port closes", func() bool { return dialReply(one) == "" })
	if got := dialReply(two); got != reply(two) {
		t.Fatalf("the port still published answers %q", got)
	}
	close(updates)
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := wire.Open(ctx, node, wire.OpDockerPorts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	next := func(want ...int) {
		t.Helper()
		var u wire.DockerPorts
		if err := wire.ReadMsg(st, &u); err != nil || !slices.Equal(u.Ports, want) {
			t.Fatalf("ports %v, %v; want %v", u.Ports, err, want)
		}
	}
	next()
	d.publish(8080, 5432)
	next(5432, 8080)
	d.publish(5432, 8080)
	d.publish(8080)
	next(8080)
}

func TestDockerConnectionWaitsForTheEngine(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	_, node := startDockerAgent(t, Config{EngineSocket: sock})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	time.AfterFunc(300*time.Millisecond, func() { (&fakeDockerd{}).serve(t, sock) })
	st, err := wire.Open(ctx, node, wire.OpDocker, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(st, "GET /_ping HTTP/1.0\r\n\r\n")
	if b, _ := io.ReadAll(st); !strings.HasSuffix(string(b), "OK") {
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
