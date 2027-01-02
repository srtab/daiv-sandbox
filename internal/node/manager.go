package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/egress"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	agentRunDir    = "/run/daiv-agent"
	sandboxHome    = "/home/daiv-sandbox"
	caInstallPath  = "/usr/local/share/ca-certificates/daiv-egress.crt"
	caBundlePath   = "/etc/ssl/certs/ca-certificates.crt"
	cleanupTimeout = 30 * time.Second
	callTimeout    = 10 * time.Minute
	execOutputMax  = agent.OutputCap + 4096
	maxNanoCPUs    = 1 << 62
	drainFile      = "draining"
)

var (
	ErrSessionNotFound   = errors.New("Session not found")
	ErrEgressUnavailable = errors.New("egress requires the egress proxy, which is not configured on this deployment")
	ErrNoEgress          = errors.New("Session has no egress proxy; nothing to refresh")
	ErrInvalidEgress     = errors.New("invalid egress config")

	errPolicyKept = errors.New("node: the sandbox was removed, but its egress policy was not deleted")
)

// egressError keeps the validation message as is while matching ErrInvalidEgress.
type egressError struct{ err error }

func (e egressError) Error() string   { return e.err.Error() }
func (e egressError) Unwrap() []error { return []error{ErrInvalidEgress, e.err} }

// Manager owns this node's sandboxes and one link per running sandbox. It takes no session
// locks itself: callers hold locks around every call on a session.
type Manager struct {
	cfg     Config
	d       driver.Driver
	store   *egress.Store
	proxy   *egress.Proxy
	locks   Locks
	now     func() time.Time
	sweepFn func(context.Context) ReapResult

	execGrace time.Duration

	mu            sync.Mutex
	slots         map[string]*slot
	timers        map[string]map[string]*execTimeout
	browserStarts map[string]api.BrowserStartResponse
	tunnels       map[string]map[uint64]context.CancelFunc
	tunnelSeq     uint64
	activity      map[string]time.Time

	browserAvailable atomic.Bool
	enginePulling    atomic.Bool

	drainMu   sync.Mutex
	draining  atomic.Bool
	drainWake chan struct{}
}

func NewManager(cfg Config, d driver.Driver, store *egress.Store, proxy *egress.Proxy) *Manager {
	m := &Manager{cfg: cfg, d: d, store: store, proxy: proxy, slots: map[string]*slot{}, timers: map[string]map[string]*execTimeout{}, activity: map[string]time.Time{}, now: time.Now, execGrace: defaultExecGrace}
	m.sweepFn = m.Reap
	m.drainWake = make(chan struct{}, 1)
	if cfg.StateDir != "" {
		if _, err := os.Stat(filepath.Join(cfg.StateDir, drainFile)); err == nil {
			m.draining.Store(true)
		}
	}
	return m
}

func (m *Manager) Draining() bool { return m.draining.Load() }

// SetDraining persists the flag in StateDir (when set), then wakes a running Announcer.
func (m *Manager) SetDraining(on bool) error {
	m.drainMu.Lock()
	defer m.drainMu.Unlock()
	if m.cfg.StateDir != "" {
		path := filepath.Join(m.cfg.StateDir, drainFile)
		if on {
			if err := os.MkdirAll(m.cfg.StateDir, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				return err
			}
		} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	m.draining.Store(on)
	select {
	case m.drainWake <- struct{}{}:
	default:
	}
	return nil
}

// touch stamps only a session that already has an entry, so deleted and unknown ids never
// get one; Create and Ensure admit a session through adopt.
func (m *Manager) touch(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.activity[id]; ok {
		m.activity[id] = m.now()
	}
}

func (m *Manager) adopt(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activity[id] = m.now()
}

func (m *Manager) lastSeen(id string) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.activity[id]
	return t, ok
}

func (m *Manager) forgetActivity(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.activity, id)
}

func (m *Manager) Create(ctx context.Context, req api.StartSessionRequest) (string, error) {
	if req.Docker && !m.EngineAvailable() {
		return "", ErrDockerUnavailable
	}
	var policy *api.EgressConfigRequest
	var caCert []byte
	if req.Egress != nil {
		if m.cfg.CACertFile == "" || m.cfg.CAKeyFile == "" || m.store == nil || m.proxy == nil {
			return "", ErrEgressUnavailable
		}
		cfg := *req.Egress
		if err := cfg.Validate(); err != nil {
			return "", egressError{err}
		}
		pem, err := m.egressCA()
		if err != nil {
			return "", err
		}
		policy, caCert = &cfg, pem
	}
	cid, err := m.d.Create(ctx, m.spec(req, caCert))
	if err != nil {
		return "", err
	}
	id := sessionid.Format(m.cfg.Node, cid)
	err = m.bootstrap(ctx, id, cid, policy)
	if err == nil && req.Docker {
		err = m.launchEngine(ctx, id)
	}
	if err != nil {
		m.discard(ctx, id, cid, req.Docker)
		return "", err
	}
	m.adopt(id)
	return id, nil
}

func (m *Manager) spec(req api.StartSessionRequest, caCert []byte) driver.SandboxSpec {
	s := driver.SandboxSpec{
		Image: req.BaseImage, Node: m.cfg.Node, Runtime: m.cfg.Runtime,
		User: fmt.Sprintf("%d:%d", m.cfg.RunUID, m.cfg.RunGID), Env: req.Environment,
		PidsLimit: m.cfg.PidsLimit, InitFiles: m.initFiles(caCert), PruneDirs: m.cfg.FsPruneDirs,
		Docker: req.Docker,
	}
	if req.Docker {
		m.addDockerClient(&s, req.Egress != nil)
	}
	if req.MemoryBytes != nil {
		s.MemoryBytes = *req.MemoryBytes
	}
	cpus := m.cfg.DefaultCpus
	if req.Cpus != nil && *req.Cpus > 0 {
		cpus = *req.Cpus
	}
	if cpus > 0 {
		s.NanoCPUs = int64(min(cpus*1e9, maxNanoCPUs))
	}
	if m.cfg.AgentDelivery == DeliveryVolume {
		s.AgentVolume = m.cfg.AgentVolume
	}
	return s
}

func (m *Manager) initFiles(caCert []byte) []driver.InitFile {
	owned := func(path string, mode int64) driver.InitFile {
		return driver.InitFile{Path: path, Dir: true, Mode: mode, UID: m.cfg.RunUID, GID: m.cfg.RunGID}
	}
	files := []driver.InitFile{owned(agent.LogicalRoot, 0o755)}
	for _, d := range []string{"repo", "repos", "skills", "tmp"} {
		files = append(files, owned(agent.LogicalRoot+"/"+d, 0o755))
	}
	files = append(files, owned(agentRunDir, 0o700), owned(sandboxHome, 0o755))
	if m.cfg.AgentDelivery == DeliveryCopy {
		files = append(files,
			driver.InitFile{Path: driver.AgentDir, Dir: true, Mode: 0o755},
			driver.InitFile{Path: driver.AgentPath, Mode: 0o555, Content: m.cfg.AgentBinary})
	}
	if caCert != nil {
		files = append(files, driver.InitFile{Path: caInstallPath, Mode: 0o644, Content: caCert})
	}
	return files
}

func (m *Manager) bootstrap(ctx context.Context, id, cid string, policy *api.EgressConfigRequest) error {
	if policy != nil {
		if err := m.store.Set(id, *policy); err != nil {
			return err
		}
	}
	if err := m.d.Start(ctx, cid); err != nil {
		return err
	}
	if policy != nil {
		code, out, err := m.d.ExecRoot(ctx, cid, []string{"update-ca-certificates"}, nil)
		if err != nil {
			return fmt.Errorf("node: update-ca-certificates: %w", err)
		}
		if code != 0 {
			return fmt.Errorf("node: update-ca-certificates exited %d: %s", code, bytes.TrimSpace(out[:min(len(out), 1024)]))
		}
	}
	return m.waitAgent(ctx, id, cid)
}

func (m *Manager) discard(ctx context.Context, id, cid string, docker bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	m.dropTimers(id)
	m.forget(id)
	if docker {
		if err := m.removeEngine(ctx, id); err != nil {
			slog.Error("removing the engine of a failed sandbox failed", obs.SessionKey, id, "error", err)
		}
	}
	switch err := m.d.Remove(ctx, cid, true); {
	case errors.Is(err, driver.ErrNotFound):
		slog.Info("the failed sandbox was already gone", obs.SessionKey, id)
	case err != nil:
		slog.Error("removing a failed sandbox failed", obs.SessionKey, id, "error", err)
	}
	if m.store != nil {
		if err := m.store.Delete(id); err != nil {
			slog.Error("deleting the egress policy failed", obs.SessionKey, id, "error", err)
		}
	}
}

// Ensure resumes a paused sandbox and starts a stopped one; its init files persist across restarts.
func (m *Manager) Ensure(ctx context.Context, id string) error {
	st, err := m.ensure(ctx, id)
	if err != nil {
		return err
	}
	if st.Docker {
		m.reviveEngine(ctx, id)
	}
	m.adopt(id)
	return nil
}

// ensure returns the sandbox's state from before it was resumed or started.
func (m *Manager) ensure(ctx context.Context, id string) (driver.State, error) {
	cid, err := m.resolve(id)
	if err != nil {
		return driver.State{}, err
	}
	st, err := m.inspect(ctx, cid)
	switch {
	case err != nil:
		return st, err
	case st.Paused:
		return st, notFound(m.d.Unpause(ctx, cid))
	case st.Running:
		return st, nil
	}
	m.dropTimers(id)
	m.closeLink(id)
	if err := m.d.Start(ctx, cid); err != nil {
		return st, notFound(err)
	}
	return st, m.waitAgent(ctx, id, cid)
}

func (m *Manager) Stop(ctx context.Context, id string) error {
	m.closeTunnels(id)
	cid, err := m.resolve(id)
	if err != nil {
		return err
	}
	st, err := m.inspect(ctx, cid)
	if err != nil {
		return err
	}
	m.dropTimers(id)
	m.closeLink(id)
	if st.Docker {
		// First: once the sandbox is stopped, nothing would stop its engine.
		if err := m.stopEngine(ctx, id); err != nil {
			return err
		}
	}
	return notFound(m.d.Stop(ctx, cid, m.cfg.StopTimeout))
}

func (m *Manager) Remove(ctx context.Context, id string) error {
	m.closeTunnels(id)
	cid, err := m.resolve(id)
	if err != nil {
		return err
	}
	st, err := m.inspect(ctx, cid)
	if err != nil {
		return err
	}
	m.dropTimers(id)
	m.forget(id)
	if st.Docker {
		// First: the engine mounts the workspace volume, which Remove deletes.
		if err := m.removeEngine(ctx, id); err != nil {
			return err
		}
	}
	if err := m.d.Remove(ctx, cid, true); err != nil {
		return notFound(err)
	}
	m.forgetActivity(id)
	if m.store == nil {
		return nil
	}
	if err := m.store.Delete(id); err != nil {
		return fmt.Errorf("%w: %w", errPolicyKept, err)
	}
	return nil
}

func (m *Manager) SetEgress(ctx context.Context, id string, cfg api.EgressConfigRequest) error {
	if err := cfg.Validate(); err != nil {
		return egressError{err}
	}
	cid, err := m.resolve(id)
	if err != nil {
		return err
	}
	if _, err := m.inspect(ctx, cid); err != nil {
		return err
	}
	if !m.hasEgress(id) {
		return ErrNoEgress
	}
	if err := m.store.Set(id, cfg); err != nil {
		return err
	}
	if m.proxy != nil {
		m.proxy.Recheck(id)
	}
	return nil
}

func (m *Manager) Count(ctx context.Context) (int, error) {
	states, err := m.d.List(ctx, m.cfg.Node)
	n := 0
	for _, s := range states {
		if s.Running {
			n++
		}
	}
	return n, err
}

// ExecEnv is the proxy environment for commands of a session with egress, nil otherwise.
func (m *Manager) ExecEnv(id string) map[string]string {
	if !m.hasEgress(id) {
		return nil
	}
	return egress.ExecEnv(caBundlePath)
}

func (m *Manager) hasEgress(id string) bool {
	if m.store == nil {
		return false
	}
	_, ok := m.store.Get(id)
	return ok
}

func (m *Manager) egressCA() ([]byte, error) {
	pem, err := os.ReadFile(m.cfg.CACertFile)
	if err != nil {
		return nil, fmt.Errorf("node: egress CA: %w", err)
	}
	return pem, nil
}

// ownedAgent is how a session's browser or engine gets its agent at path in dir: from a volume, or as files.
func (m *Manager) ownedAgent(dir, path string) (volume string, files []driver.InitFile) {
	if m.cfg.AgentDelivery == DeliveryVolume {
		return m.cfg.AgentVolume, nil
	}
	return "", []driver.InitFile{
		{Path: dir, Dir: true, Mode: 0o755},
		{Path: path, Mode: 0o555, Content: m.cfg.AgentBinary},
	}
}

// Call runs op on the session's agent; exec.get takes wire.ExecGetArgs and *api.ExecStatus.
func (m *Manager) Call(ctx context.Context, id string, op wire.Op, args, out any) error {
	if op == wire.OpExecGet {
		return m.execGet(ctx, id, args, out)
	}
	if rd, ok := out.(*api.FsReadResponse); ok && op == wire.OpFsRead {
		req, okReq := args.(api.FsReadRequest)
		if !okReq {
			return fmt.Errorf("node: %s takes api.FsReadRequest", wire.OpFsRead)
		}
		resp, body, err := m.ReadFile(ctx, id, req)
		*rd = withContent(resp, body)
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return m.do(ctx, id, op, func(s *yamux.Session) error { return wire.Call(ctx, s, op, args, out) })
}

func (m *Manager) execGet(ctx context.Context, id string, args, out any) error {
	a, okArgs := args.(wire.ExecGetArgs)
	st, okOut := out.(*api.ExecStatus)
	if !okArgs || !okOut {
		return fmt.Errorf("node: %s takes wire.ExecGetArgs and *api.ExecStatus", wire.OpExecGet)
	}
	wait := wire.Seconds(min(a.WaitSeconds, math.MaxInt32))
	limit := callTimeout + wait
	t := m.timeoutOf(id, a.ExecID)
	if t != nil {
		limit = m.execGrace + min(wait, max(time.Until(t.overrun), 0))
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := m.fetchExec(ctx, id, a, st)
	switch {
	case t == nil:
	case ended(*st, err):
		m.forgetExec(id, a.ExecID)
	case silent(err), err == nil && !time.Now().Before(t.overrun):
		t.stop()
		return unavailable(errAgentFailed)
	}
	return err
}

func (m *Manager) fetchExec(ctx context.Context, id string, a wire.ExecGetArgs, st *api.ExecStatus) error {
	return m.do(ctx, id, wire.OpExecGet, func(s *yamux.Session) error {
		body, err := wire.CallReadBody(ctx, s, wire.OpExecGet, a, st, execOutputMax)
		st.Output = string(body)
		return err
	})
}

// ReadFile returns the agent's reply, without content, and its body: the page's text or a binary file's bytes.
func (m *Manager) ReadFile(ctx context.Context, id string, req api.FsReadRequest) (api.FsReadResponse, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var resp api.FsReadResponse
	var body []byte
	err := m.do(ctx, id, wire.OpFsRead, func(s *yamux.Session) error {
		var err error
		body, err = wire.CallReadBody(ctx, s, wire.OpFsRead, req, &resp, agent.ReadMaxBytes)
		return err
	})
	return resp, body, err
}

func (m *Manager) CallWithBody(ctx context.Context, id string, op wire.Op, args any, body io.Reader, out any) error {
	if body == nil {
		body = strings.NewReader("")
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return m.do(ctx, id, op, func(s *yamux.Session) error {
		return wire.CallWithBody(ctx, s, op, args, bodyReader{body}, out)
	})
}

func notFound(err error) error {
	if errors.Is(err, driver.ErrNotFound) {
		return ErrSessionNotFound
	}
	return err
}

// resolve accepts only this node's ids; inspect then pins the container Docker resolved.
func (m *Manager) resolve(id string) (string, error) {
	node, cid, err := sessionid.Parse(id)
	if err != nil || node != m.cfg.Node {
		return "", ErrSessionNotFound
	}
	return cid, nil
}

func (m *Manager) inspect(ctx context.Context, cid string) (driver.State, error) {
	st, err := m.d.Inspect(ctx, cid)
	if err != nil {
		return st, notFound(err)
	}
	if st.ID != cid || st.Node != m.cfg.Node {
		return st, ErrSessionNotFound
	}
	return st, nil
}
