package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/driver"
)

// fakeDriver keeps sandboxes in memory; each one is an in-process agent whose WorkspaceRoot is
// a temp dir, and Attach serves it over net.Pipe.
type fakeDriver struct {
	stopTimeouts []time.Duration
	stopErrs     int // how many of the next Stop calls fail
	t            *testing.T

	mu         sync.Mutex
	containers map[string]*fakeContainer
	volumes    map[string]time.Time // workspace volume name -> creation time
	aliases    map[string]string
	created    []string

	attachErr    error
	deadAttaches int
	execCode     int
	execErr      error

	attaches, initCopies, execRoots, starts int
	execArgv                                [][]string

	images  map[string]bool
	pullErr error
	pulls   []string

	// Browser scripts: launch.py exits launchExit after launchDelay; ops journals ExecAs argv and stops/removes.
	launchExit     int
	launchDelay    time.Duration
	unreadableTabs bool
	ops            []string

	// The agent's yamux send loop takes dropMu; stopLocked holds mu while that loop drains.
	dropMu    sync.Mutex
	dropReply string

	// Reaper seams: afterList runs once, after the next List has taken its snapshot; both hooks run outside mu.
	afterList     func()
	beforeInspect func(id string)
	afterInspect  func()
	beforeRemove  func(id string)
	now           func() time.Time
	removeErr     map[string]error
	stopEngineErr error
	pullGate      chan struct{}    // PullImage waits for it to close, when set
	listErr       map[string]error // by method: List, ListBrowsers or ListWorkspaces
	listHangs     bool

	dialers                        map[string]*fakeDialer
	dialersCreated, dialersRemoved []string
	dialerAttachErrs               int
	selfImages                     map[string]string
	selfNetworks                   map[string][]string
	hostNetworks                   []netip.Prefix
}

type fakeDialer struct {
	spec    driver.DialerSpec
	running bool
	links   []*fakeLink
}

// fakeLink is sandboxd's end of a dialer link, peer the dialer's; closed is closed once sandboxd's end is.
type fakeLink struct {
	net.Conn
	peer   net.Conn
	once   sync.Once
	closed chan struct{}
}

func (l *fakeLink) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Conn.Close()
}

type fakeContainer struct {
	id      string
	spec    driver.SandboxSpec
	browser *driver.BrowserSpec
	engine  *driver.EngineSpec
	old     bool // an engine from before the workspace was marked as shared
	dockerd *http.Server
	files   map[string]driver.InitFile
	copied  []driver.InitFile
	memory  int64
	cpus    int64
	pids    int64
	root    string
	run     string
	egress  string // the egress listener, or a browser's SOCKS listener
	running bool
	paused  bool
	created time.Time
	agent   *agent.Agent
	stop    func()
	conns   []net.Conn
	hostile func(net.Conn) // serves the attaches instead of agent, until the container stops
	copyErr error

	launched  bool // a browser's Chromium
	extension string
	tabs      []string
	oomKilled bool

	workspace  string
	finishedAt time.Time
}

var _ driver.Driver = (*fakeDriver)(nil)

func newFakeDriver(t *testing.T) *fakeDriver {
	return &fakeDriver{t: t, containers: map[string]*fakeContainer{}, aliases: map[string]string{}, images: map[string]bool{},
		volumes: map[string]time.Time{}, dialers: map[string]*fakeDialer{}, selfImages: map[string]string{},
		selfNetworks: map[string][]string{}, hostNetworks: []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}, now: time.Now}
}

func randomContainerID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (f *fakeDriver) Runtimes(context.Context) ([]string, error) {
	return []string{"runc", "runsc"}, nil
}

func (f *fakeDriver) DaemonName(context.Context) (string, error) { return "fake-host", nil }

func (f *fakeDriver) ListNodeServices(context.Context) ([]driver.NodeService, error) {
	return nil, nil
}

func (f *fakeDriver) EnsureAgent(context.Context, string, map[string][]byte) (string, error) {
	return "daiv-sandbox-agent-fake", nil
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
	ws := "daiv-sandbox-ws-" + id[:16]
	f.volumes[ws] = f.now()
	f.containers[id] = &fakeContainer{id: id, spec: s, root: root, run: run, files: fileMap(s.InitFiles), workspace: ws,
		created: f.now()}
	f.created = append(f.created, id)
	return id, nil
}

func fileMap(files []driver.InitFile) map[string]driver.InitFile {
	m := map[string]driver.InitFile{}
	for _, file := range files {
		m[path.Clean(file.Path)] = file
	}
	return m
}

func (f *fakeDriver) lookupAny(id string) (*fakeContainer, error) {
	if real, ok := f.aliases[id]; ok {
		id = real
	}
	c := f.containers[id]
	if c == nil {
		return nil, fmt.Errorf("%w: %s", driver.ErrNotFound, id)
	}
	return c, nil
}

func (f *fakeDriver) lookup(id string) (*fakeContainer, error) {
	c, err := f.lookupAny(id)
	if err == nil && (c.browser != nil || c.engine != nil) {
		return nil, fmt.Errorf("%w: %s is not a sandbox", driver.ErrNotFound, id)
	}
	return c, err
}

func (f *fakeDriver) lookupBrowser(id string) (*fakeContainer, error) {
	c, err := f.lookupAny(id)
	if err == nil && c.browser == nil {
		return nil, fmt.Errorf("%w: %s is not a browser", driver.ErrNotFound, id)
	}
	return c, err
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
	f.runAgent(c, id)
	return nil
}

func (f *fakeDriver) runAgent(c *fakeContainer, id string) {
	cfg := agent.Config{SocketDir: c.run, WorkspaceRoot: c.root, EgressListen: c.egress}
	if c.browser != nil {
		cfg = agent.Config{SocketDir: c.run, WorkspaceRoot: c.root, Browser: true, SocksListen: c.egress}
	}
	if c.engine != nil {
		cfg = agent.Config{SocketDir: c.run, WorkspaceRoot: c.root, EgressListen: c.egress, EngineSocket: filepath.Join(c.run, "engine.sock")}
		c.serveDocker(f.t, cfg.EngineSocket)
	}
	cfg.Docker = c.spec.Docker
	c.agent = agent.New(cfg)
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
}

func (f *fakeDriver) stopLocked(c *fakeContainer) {
	if c.dockerd != nil {
		c.dockerd.Close()
		c.dockerd = nil
	}
	if c.stop != nil {
		c.stop()
		c.stop = nil
	}
	for _, conn := range c.conns {
		conn.Close()
	}
	c.conns, c.hostile = nil, nil
	if c.running {
		c.finishedAt = f.now()
	}
	c.running, c.paused, c.launched = false, false, false
}

func (f *fakeDriver) Stop(_ context.Context, id string, timeout time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopTimeouts = append(f.stopTimeouts, timeout)
	f.ops = append(f.ops, "Stop")
	if f.stopErrs > 0 {
		f.stopErrs--
		return fmt.Errorf("%w: stop failed", driver.ErrUnavailable)
	}
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	f.stopLocked(c)
	return nil
}

func (f *fakeDriver) Remove(_ context.Context, id string, withWorkspace bool) error {
	f.mu.Lock()
	hook := f.beforeRemove
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "Remove")
	c, err := f.lookup(id)
	if err != nil {
		return err
	}
	if err := f.removeErr[c.id]; err != nil {
		return err
	}
	f.stopLocked(c)
	delete(f.containers, c.id)
	if withWorkspace {
		delete(f.volumes, c.workspace)
	}
	for name, real := range f.aliases {
		if real == c.id {
			delete(f.aliases, name)
		}
	}
	return nil
}

func (f *fakeDriver) Inspect(_ context.Context, id string) (driver.State, error) {
	f.mu.Lock()
	hook, after := f.beforeInspect, f.afterInspect
	f.mu.Unlock()
	if after != nil {
		defer after()
	}
	if hook != nil {
		hook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookup(id)
	if err != nil {
		return driver.State{}, err
	}
	return driver.State{
		ID: c.id, Node: c.spec.Node, Running: c.running, Paused: c.paused, Docker: c.spec.Docker,
		FinishedAt: c.finishedAt, Workspace: c.workspace, Created: c.created,
	}, nil
}

func (f *fakeDriver) List(ctx context.Context, node string) ([]driver.State, error) {
	f.mu.Lock()
	if f.listHangs {
		f.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.listErr["List"]; err != nil {
		f.mu.Unlock()
		return nil, err
	}
	var out []driver.State
	for _, id := range f.created {
		if c := f.containers[id]; c != nil && c.spec.Node == node {
			out = append(out, driver.State{
				ID: c.id, Node: c.spec.Node, Running: c.running, Paused: c.paused, Workspace: c.workspace,
				Created: c.created,
			})
		}
	}
	hook := f.afterList
	f.afterList = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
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
	c, err := f.lookupAny(id)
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
	if c.hostile != nil {
		go c.hostile(agentEnd)
		return nodeEnd, nil
	}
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

func (f *fakeDriver) CreateBrowser(_ context.Context, s driver.BrowserSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.images[s.Image] {
		if err := f.pullLocked(s.Image); err != nil {
			return "", fmt.Errorf("%w: %w", driver.ErrImageUnavailable, err)
		}
	}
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
	f.initCopies += len(s.InitFiles)
	f.containers[id] = &fakeContainer{
		id: id, browser: &s, root: root, run: run, files: fileMap(s.InitFiles),
		memory: s.MemoryBytes, cpus: s.NanoCPUs, pids: s.PidsLimit,
	}
	f.created = append(f.created, id)
	return id, nil
}

func (f *fakeDriver) FindBrowser(_ context.Context, node, sessionID string) (driver.BrowserState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.containers {
		if b := c.browser; b != nil && b.Node == node && b.SessionID == sessionID {
			return driver.BrowserState{ID: c.id, Running: c.running, OOMKilled: c.oomKilled, MemoryBytes: c.memory, NanoCPUs: c.cpus}, nil
		}
	}
	return driver.BrowserState{}, fmt.Errorf("%w: no browser for session %s", driver.ErrNotFound, sessionID)
}

func (f *fakeDriver) StartBrowser(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookupBrowser(id)
	if err != nil {
		return err
	}
	f.starts++
	if !c.running {
		c.egress = freeAddr(f.t)
		f.runAgent(c, id)
	}
	return nil
}

func (f *fakeDriver) StopBrowser(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "StopBrowser")
	c, err := f.lookupBrowser(id)
	if err != nil {
		return err
	}
	f.stopLocked(c)
	return nil
}

func (f *fakeDriver) RemoveBrowser(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "RemoveBrowser")
	c, err := f.lookupBrowser(id)
	if err != nil {
		return err
	}
	f.stopLocked(c)
	delete(f.containers, c.id)
	return nil
}

func (f *fakeDriver) UpdateBrowser(_ context.Context, id string, memoryBytes, nanoCPUs, pidsLimit int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookupBrowser(id)
	if err != nil {
		return err
	}
	c.memory, c.cpus, c.pids = memoryBytes, nanoCPUs, pidsLimit
	return nil
}

const fakeWSPath = "/devtools/browser/fake"

// ExecAs plays launch.py and save_tabs.py on the browser's open tabs, which stand for its profile.
func (f *fakeDriver) ExecAs(ctx context.Context, id, _ string, argv []string) (int, []byte, []byte, error) {
	f.mu.Lock()
	f.ops = append(f.ops, "ExecAs "+strings.Join(argv, " "))
	c, err := f.lookupBrowser(id)
	if err == nil && !c.running {
		err = fmt.Errorf("%w: browser %s is not running", driver.ErrUnavailable, id)
	}
	delay := f.launchDelay
	f.mu.Unlock()
	if err != nil {
		return -1, nil, nil, err
	}
	if len(argv) < 3 || argv[0] != "python3" || argv[1] != "-I" {
		return -1, nil, nil, fmt.Errorf("fakeDriver: ExecAs not scripted: %q", argv)
	}
	script, args := argv[2], argv[3:]
	switch {
	case script == "/opt/daiv/save_tabs.py" && slices.Equal(args, []string{"--close"}):
		f.mu.Lock()
		defer f.mu.Unlock()
		c.launched = false
		return 0, fakeJSON(map[string]any{"saved_urls": orEmpty(c.tabs)}), nil, nil
	case script == "/opt/daiv/launch.py" && slices.Equal(args, []string{"--probe"}):
		f.mu.Lock()
		defer f.mu.Unlock()
		if !c.launched {
			return 3, nil, nil, nil
		}
		return 0, launchReport(nil, "running", c.extension), nil, nil
	case script == "/opt/daiv/launch.py":
		if delay > 0 {
			t := time.NewTimer(delay)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return -1, nil, nil, fmt.Errorf("%w: %w", driver.ErrUnavailable, ctx.Err())
			case <-t.C:
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.launchExit != 0 {
			return f.launchExit, nil, []byte("fake launch failed\n"), nil
		}
		if c.launched {
			return 0, launchReport(nil, "running", c.extension), nil, nil
		}
		c.launched, c.extension = true, flagValue(args, "--extension")
		tabs, urls := "empty", c.tabs
		if len(urls) > 0 {
			tabs = "restored"
		}
		if f.unreadableTabs {
			tabs, urls = "unreadable", nil
		}
		return 0, launchReport(urls, tabs, c.extension), nil, nil
	}
	return -1, nil, nil, fmt.Errorf("fakeDriver: ExecAs not scripted: %q", argv)
}

func launchReport(urls []string, tabs, extension string) []byte {
	return fakeJSON(map[string]any{"browser_ws_path": fakeWSPath, "restored_urls": orEmpty(urls), "tabs": tabs, "extension": extension})
}

func fakeJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func (f *fakeDriver) CopyFiles(_ context.Context, id string, files []driver.InitFile) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookupAny(id)
	if err != nil {
		return err
	}
	if c.copyErr != nil {
		return c.copyErr
	}
	c.copied = append(c.copied, files...)
	for _, file := range files {
		c.files[path.Clean(file.Path)] = file
	}
	return nil
}

func (f *fakeDriver) PathExists(_ context.Context, id, p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.lookupAny(id)
	if err != nil {
		return false, err
	}
	_, ok := c.files[path.Clean(p)]
	return ok, nil
}

func (f *fakeDriver) ImagePresent(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[ref], nil
}

func (f *fakeDriver) PullImage(_ context.Context, ref string) error {
	f.mu.Lock()
	gate := f.pullGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pullLocked(ref)
}

func (f *fakeDriver) pullLocked(ref string) error {
	f.pulls = append(f.pulls, ref)
	if f.pullErr != nil {
		return f.pullErr
	}
	f.images[ref] = true
	return nil
}

func (f *fakeDriver) browserOf(sessionID string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.containers {
		if c.browser != nil && c.browser.SessionID == sessionID {
			return c
		}
	}
	return nil
}

func (f *fakeDriver) fileOf(id, p string) (driver.InitFile, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil {
		return driver.InitFile{}, false
	}
	file, ok := c.files[p]
	return file, ok
}

func (f *fakeDriver) journal() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ops)
}

func (f *fakeDriver) ListBrowsers(_ context.Context, node string) ([]driver.OwnedRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.listErr["ListBrowsers"]; err != nil {
		return nil, err
	}
	var out []driver.OwnedRef
	for _, c := range f.containers {
		if b := c.browser; b != nil && b.Node == node {
			out = append(out, driver.OwnedRef{ID: c.id, SessionID: b.SessionID})
		}
	}
	return out, nil
}

func (f *fakeDriver) ListWorkspaces(_ context.Context, _ string) ([]driver.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.listErr["ListWorkspaces"]; err != nil {
		return nil, err
	}
	var out []driver.Workspace
	for name, created := range f.volumes {
		out = append(out, driver.Workspace{Name: name, CreatedAt: created})
	}
	return out, nil
}

func (f *fakeDriver) RemoveWorkspace(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "RemoveWorkspace "+name)
	delete(f.volumes, name)
	return nil
}

func (f *fakeDriver) setFinished(id string, t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[id].finishedAt = t
}

func (f *fakeDriver) setCreated(id string, t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[id].created = t
}

func (f *fakeDriver) addVolume(name string, created time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes[name] = created
}

// EnsureDialer plays the Docker driver: it keeps one running dialer of exactly the spec, and removes the node's others.
func (f *fakeDriver) EnsureDialer(_ context.Context, s driver.DialerSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "EnsureDialer "+s.Image)
	keep := ""
	for _, id := range slices.Sorted(maps.Keys(f.dialers)) {
		dl := f.dialers[id]
		if dl.spec.Node != s.Node {
			continue
		}
		if keep == "" && dl.running && dl.spec == s {
			keep = id
			continue
		}
		f.removeDialerLocked(id)
	}
	if keep != "" {
		return keep, nil
	}
	id := randomContainerID()
	f.dialers[id] = &fakeDialer{spec: s, running: true}
	f.dialersCreated = append(f.dialersCreated, id)
	return id, nil
}

func (f *fakeDriver) AttachDialer(_ context.Context, id string, flags []string) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, strings.Join(append([]string{"AttachDialer", id}, flags...), " "))
	dl := f.dialers[id]
	if dl == nil {
		return nil, fmt.Errorf("%w: dialer %s", driver.ErrNotFound, id)
	}
	if f.dialerAttachErrs > 0 {
		f.dialerAttachErrs--
		return nil, fmt.Errorf("%w: dialer link exited with code 1", driver.ErrUnavailable)
	}
	if !dl.running {
		return nil, fmt.Errorf("%w: dialer %s is not running", driver.ErrUnavailable, id)
	}
	nodeEnd, dialerEnd := net.Pipe()
	link := &fakeLink{Conn: nodeEnd, peer: dialerEnd, closed: make(chan struct{})}
	dl.links = append(dl.links, link)
	go func() {
		_ = dialer.ServeLink(dialerEnd, time.Second, dialer.Filter{})
		dialerEnd.Close()
	}()
	return link, nil
}

func (f *fakeDriver) RemoveDialer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "RemoveDialer "+id)
	if f.dialers[id] == nil {
		return fmt.Errorf("%w: dialer %s", driver.ErrNotFound, id)
	}
	f.removeDialerLocked(id)
	return nil
}

func (f *fakeDriver) removeDialerLocked(id string) {
	f.dropDialerLocked(id)
	f.dialersRemoved = append(f.dialersRemoved, id)
}

func (f *fakeDriver) dropDialerLocked(id string) {
	for _, l := range f.dialers[id].links {
		l.peer.Close()
	}
	delete(f.dialers, id)
}

func (f *fakeDriver) SelfImage(_ context.Context, selfID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.selfImages[selfID]
	if !ok {
		return "", fmt.Errorf("%w: container %s", driver.ErrNotFound, selfID)
	}
	return img, nil
}

func (f *fakeDriver) SelfNetworks(_ context.Context, selfID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.selfImages[selfID]; !ok {
		return nil, fmt.Errorf("%w: container %s", driver.ErrNotFound, selfID)
	}
	return slices.Clone(f.selfNetworks[selfID]), nil
}

func (f *fakeDriver) HostNetworks(_ context.Context, image string) ([]netip.Prefix, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "HostNetworks "+image)
	if len(f.hostNetworks) == 0 {
		return nil, fmt.Errorf("%w: no address", driver.ErrUnavailable)
	}
	return slices.Clone(f.hostNetworks), nil
}

// addDialer puts a dialer in place as an earlier sandboxd would have, outside the created list.
func (f *fakeDriver) addDialer(s driver.DialerSpec, running bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := randomContainerID()
	f.dialers[id] = &fakeDialer{spec: s, running: running}
	return id
}

// removeDialerByHand is `docker rm -f` on the dialer, and waits until sandboxd's end of every link has shut down.
func (f *fakeDriver) removeDialerByHand(id string) {
	f.mu.Lock()
	links := slices.Clone(f.dialers[id].links)
	f.dropDialerLocked(id)
	f.mu.Unlock()
	for _, l := range links {
		select {
		case <-l.closed:
		case <-time.After(5 * time.Second):
			f.t.Fatal("sandboxd's end of the dialer link stayed open")
		}
	}
}

func (f *fakeDriver) dialerSpecOf(id string) (driver.DialerSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dl := f.dialers[id]; dl != nil {
		return dl.spec, true
	}
	return driver.DialerSpec{}, false
}

func (f *fakeDriver) dialerLists() (created, removed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dialersCreated), slices.Clone(f.dialersRemoved)
}
