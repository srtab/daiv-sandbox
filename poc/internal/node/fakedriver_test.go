package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/agent"
	"github.com/srtab/daiv-sandbox/poc/internal/driver"
)

// fakeDriver keeps sandboxes in memory; each one is an in-process agent whose WorkspaceRoot is
// a temp dir, and Attach serves it over net.Pipe.
type fakeDriver struct {
	t *testing.T

	mu         sync.Mutex
	containers map[string]*fakeContainer
	aliases    map[string]string
	created    []string

	attachErr    error
	deadAttaches int
	execCode     int
	execErr      error

	attaches, initCopies, execRoots, starts int
	execArgv                                [][]string

	// The agent's yamux send loop takes dropMu; stopLocked holds mu while that loop drains.
	dropMu    sync.Mutex
	dropReply string
}

type fakeContainer struct {
	id      string
	spec    driver.SandboxSpec
	root    string
	run     string
	egress  string
	running bool
	paused  bool
	agent   *agent.Agent
	stop    func()
	conns   []net.Conn
}

var _ driver.Driver = (*fakeDriver)(nil)

func newFakeDriver(t *testing.T) *fakeDriver {
	return &fakeDriver{t: t, containers: map[string]*fakeContainer{}, aliases: map[string]string{}}
}

func randomContainerID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (f *fakeDriver) EnsureAgent(context.Context, string, map[string][]byte) (string, error) {
	return "daiv-poc-agent-fake", nil
}

func (f *fakeDriver) Create(_ context.Context, s driver.SandboxSpec) (string, error) {
	root := f.t.TempDir()
	run, err := os.MkdirTemp("", "fd")
	if err != nil {
		return "", err
	}
	id := randomContainerID()
	f.t.Cleanup(func() {
		f.mu.Lock()
		if c := f.containers[id]; c != nil {
			f.stopLocked(c)
		}
		f.mu.Unlock()
		os.RemoveAll(run)
	})
	for _, file := range s.InitFiles {
		rel, ok := strings.CutPrefix(file.Path, agent.LogicalRoot)
		if !ok || rel != "" && rel[0] != '/' {
			continue
		}
		p := filepath.Join(root, rel)
		if file.Dir {
			err = os.MkdirAll(p, fs.FileMode(file.Mode))
		} else {
			err = os.WriteFile(p, file.Content, fs.FileMode(file.Mode))
		}
		if err != nil {
			return "", err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initCopies += len(s.InitFiles)
	f.containers[id] = &fakeContainer{id: id, spec: s, root: root, run: run}
	f.created = append(f.created, id)
	return id, nil
}

func (f *fakeDriver) lookup(id string) (*fakeContainer, error) {
	if real, ok := f.aliases[id]; ok {
		id = real
	}
	c := f.containers[id]
	if c == nil {
		return nil, fmt.Errorf("%w: %s", driver.ErrNotFound, id)
	}
	return c, nil
}

func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func (f *fakeDriver) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	f.starts++
	if c.running {
		return nil
	}
	c.egress = freeAddr(f.t)
	c.agent = agent.New(agent.Config{SocketDir: c.run, WorkspaceRoot: c.root, EgressListen: c.egress})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a := c.agent
	go func() {
		defer close(done)
		if err := a.Run(ctx); err != nil {
			f.t.Logf("agent %s: %v", id, err)
		}
	}()
	c.stop = func() { cancel(); <-done }
	c.running = true
	return nil
}

func (f *fakeDriver) stopLocked(c *fakeContainer) {
	if c.stop != nil {
		c.stop()
		c.stop = nil
	}
	for _, conn := range c.conns {
		conn.Close()
	}
	c.conns = nil
	c.running, c.paused = false, false
}

func (f *fakeDriver) Stop(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	f.stopLocked(c)
	return nil
}

func (f *fakeDriver) Remove(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	f.stopLocked(c)
	delete(f.containers, c.id)
	for name, real := range f.aliases {
		if real == c.id {
			delete(f.aliases, name)
		}
	}
	return nil
}

func (f *fakeDriver) Inspect(_ context.Context, id string) (driver.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return driver.State{}, err
	}
	return driver.State{ID: c.id, Node: c.spec.Node, Running: c.running, Paused: c.paused}, nil
}

func (f *fakeDriver) List(_ context.Context, node string) ([]driver.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []driver.State
	for _, c := range f.containers {
		if c.spec.Node == node {
			out = append(out, driver.State{ID: c.id, Node: c.spec.Node, Running: c.running, Paused: c.paused})
		}
	}
	return out, nil
}

func (f *fakeDriver) ExecRoot(_ context.Context, id string, argv []string, _ io.Reader) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execRoots++
	f.execArgv = append(f.execArgv, argv)
	c, err := f.lookup(id)
	if err != nil {
		return -1, nil, err
	}
	if !c.running {
		return -1, nil, fmt.Errorf("%w: %s is not running", driver.ErrUnavailable, id)
	}
	return f.execCode, []byte("fake exec output\n"), f.execErr
}

func (f *fakeDriver) Attach(_ context.Context, id string) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attaches++
	c, err := f.lookup(id)
	if err != nil {
		return nil, err
	}
	if f.attachErr != nil {
		return nil, f.attachErr
	}
	if !c.running || c.paused {
		return nil, fmt.Errorf("%w: %s is not running", driver.ErrUnavailable, id)
	}
	nodeEnd, agentEnd := net.Pipe()
	if f.deadAttaches > 0 {
		f.deadAttaches--
		agentEnd.Close()
		return nodeEnd, nil
	}
	c.conns = append(c.conns, agentEnd)
	go func() { _ = c.agent.ServeAttach(&replyDropper{Conn: agentEnd, f: f}) }()
	return nodeEnd, nil
}

// dropNextReply kills the attach, instead of sending it, when the agent next writes bytes
// containing marker: the agent has run the request but the node never sees the reply.
func (f *fakeDriver) dropNextReply(marker string) {
	f.dropMu.Lock()
	defer f.dropMu.Unlock()
	f.dropReply = marker
}

type replyDropper struct {
	net.Conn
	f *fakeDriver
}

func (r *replyDropper) Write(p []byte) (int, error) {
	r.f.dropMu.Lock()
	drop := r.f.dropReply != "" && strings.Contains(string(p), r.f.dropReply)
	if drop {
		r.f.dropReply = ""
	}
	r.f.dropMu.Unlock()
	if drop {
		r.Conn.Close()
		return 0, io.ErrClosedPipe
	}
	return r.Conn.Write(p)
}

func (f *fakeDriver) Pause(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	c.paused = c.running
	return nil
}

func (f *fakeDriver) Unpause(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	c.paused = false
	return nil
}

// drop closes every live attach of a sandbox, as if its attach process died.
func (f *fakeDriver) drop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	for _, conn := range c.conns {
		conn.Close()
	}
	c.conns = nil
}

func (f *fakeDriver) alias(name, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aliases[name] = id
}

func (f *fakeDriver) set(fn func(f *fakeDriver)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeDriver) read(fn func(f *fakeDriver) int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fn(f)
}

func (f *fakeDriver) container(id string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[id]
}
