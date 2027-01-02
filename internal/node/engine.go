package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path"
	"slices"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/egress"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	dockerConfigDir = sandboxHome + "/.docker"
	// crypto/x509 reads every file of this directory besides the system bundle.
	engineCAPath        = "/etc/ssl/certs/daiv-egress.crt"
	engineOpenTimeout   = 90 * time.Second
	engineReviveTimeout = 20 * time.Second
)

var (
	ErrDockerUnavailable = errors.New("docker requires a gVisor runtime for the engine, which is not configured on this deployment")

	errEngineNotRunning = errors.New("node: the session's Docker engine is not running")
	errEnginePulling    = errors.New("node: the engine image is being pulled")
)

// CheckEngineRuntime refuses a runtime that would run the engine's root on the host's kernel, or break its DNS.
func CheckEngineRuntime(name, command string, args []string) (warning string, err error) {
	switch {
	case command == "":
		return "", fmt.Errorf("DAIV_SANDBOX_ENGINE_RUNTIME=%s is not registered with Docker by path", name)
	case path.Base(command) != "runsc":
		return "", fmt.Errorf("DAIV_SANDBOX_ENGINE_RUNTIME=%s must be gVisor (runsc), not %s", name, command)
	case !slices.Contains(args, "--net-raw") && !slices.Contains(args, "--net-raw=true"):
		return "", fmt.Errorf("DAIV_SANDBOX_ENGINE_RUNTIME=%s must be registered with --net-raw in its runtimeArgs", name)
	case !slices.Contains(args, "--file-access-mounts=exclusive"):
		return fmt.Sprintf("DAIV_SANDBOX_ENGINE_RUNTIME=%s is registered without --file-access-mounts=exclusive in its runtimeArgs, "+
			"so the sessions' Docker engines unpack images slowly", name), nil
	}
	return "", nil
}

func (m *Manager) EngineAvailable() bool { return m.cfg.EngineRuntime != "" }

// PullEngineImage saves the first Docker session the wait.
func (m *Manager) PullEngineImage(ctx context.Context) {
	ok, err := m.d.ImagePresent(ctx, m.cfg.EngineImage)
	if err == nil && !ok {
		slog.Info("pulling the engine image", "image", m.cfg.EngineImage)
		err = m.d.PullImage(ctx, m.cfg.EngineImage)
	}
	if err != nil {
		slog.Error("cannot pull the engine image; the next session with docker tries again", "image", m.cfg.EngineImage, "error", err)
	}
}

func engineKey(id string) string { return id + "/engine" }

// addDockerClient points Docker clients in the sandbox at the engine; the request's own variables win.
func (m *Manager) addDockerClient(s *driver.SandboxSpec, withEgress bool) {
	env := map[string]string{
		"DOCKER_HOST": "unix://" + agentRunDir + "/" + agent.DockerSocketName,
		// Testcontainers mounts this path of the engine into its own containers.
		"TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE": "/var/run/docker.sock",
		// Without it Testcontainers takes the sandbox for a container of the engine, and dials the engine's bridge.
		"TESTCONTAINERS_HOST_OVERRIDE": "localhost",
		"DOCKER_CONFIG":                dockerConfigDir,
	}
	s.InitFiles = append(s.InitFiles,
		driver.InitFile{Path: dockerConfigDir, Dir: true, Mode: 0o700, UID: m.cfg.RunUID, GID: m.cfg.RunGID})
	if withEgress {
		s.InitFiles = append(s.InitFiles,
			driver.InitFile{Path: dockerConfigDir + "/config.json", Mode: 0o600, UID: m.cfg.RunUID, GID: m.cfg.RunGID,
				Content: dockerClientConfig()})
	}
	maps.Copy(env, s.Env)
	s.Env = env
}

// dockerClientConfig makes the Docker CLI pass the egress proxy to the containers and builds it starts.
func dockerClientConfig() []byte {
	type proxy struct {
		HTTP  string `json:"httpProxy"`
		HTTPS string `json:"httpsProxy"`
		No    string `json:"noProxy"`
	}
	b, _ := json.Marshal(map[string]map[string]proxy{
		"proxies": {"default": {driver.EngineEgressURL, driver.EngineEgressURL, egress.LoopbackHosts}},
	})
	return b
}

// launchEngine creates and starts a session's engine, which it does not have yet.
func (m *Manager) launchEngine(ctx context.Context, id string) error {
	eid, err := m.createEngine(ctx, id)
	if err != nil {
		return err
	}
	return m.startEngine(ctx, id, eid)
}

// startEngine does not wait for dockerd: the engine's agent holds the first Docker connections until it listens. The
// caller holds the session's lock, as for launchEngine.
func (m *Manager) startEngine(ctx context.Context, id, eid string) error {
	if err := m.d.StartEngine(ctx, eid); err != nil {
		return err
	}
	return m.waitLink(ctx, engineKey(id), eid, m.sandboxEgress(id), errEngineNotRunning)
}

func (m *Manager) createEngine(ctx context.Context, id string) (string, error) {
	cid, err := m.resolve(id)
	if err != nil {
		return "", err
	}
	sandbox, err := m.inspect(ctx, cid)
	if err != nil {
		return "", err
	}
	spec := driver.EngineSpec{
		Image: m.cfg.EngineImage, Node: m.cfg.Node, Runtime: m.cfg.EngineRuntime, SessionID: id, Workspace: sandbox.Workspace,
		MemoryBytes: m.cfg.EngineMemoryBytes, NanoCPUs: nanoCPUs(m.cfg.EngineCpus), PidsLimit: m.cfg.EnginePidsLimit,
	}
	spec.AgentVolume, spec.InitFiles = m.ownedAgent(driver.AgentDir, driver.AgentPath)
	if m.hasEgress(id) {
		pem, err := m.egressCA()
		if err != nil {
			return "", err
		}
		spec.Env = egress.ProxyEnv()
		spec.InitFiles = append(spec.InitFiles, driver.InitFile{Path: engineCAPath, Mode: 0o644, Content: pem})
		files, err := containerCAFiles(pem)
		if err != nil {
			slog.Error("the engine's containers will not trust the egress CA", obs.SessionKey, id, "error", err)
		}
		spec.InitFiles = append(spec.InitFiles, files...)
	}
	eid, err := m.d.CreateEngine(ctx, spec)
	if errors.Is(err, driver.ErrImageUnavailable) {
		slog.Error("creating the engine failed: image unavailable", obs.SessionKey, id, "image", spec.Image, "error", err)
		return "", unavailable(err)
	}
	return eid, err
}

// containerCAFiles is what the engine's agent mounts into containers and build steps (internal/agent/runc.go).
func containerCAFiles(ca []byte) ([]driver.InitFile, error) {
	roots, err := os.ReadFile(caBundlePath)
	if err != nil {
		return nil, err
	}
	bundle := slices.Concat(bytes.TrimSpace(roots), []byte("\n"), ca)
	java, err := egress.JavaTrustStore(bundle)
	if err != nil {
		return nil, err
	}
	mounted := agent.ContainerCADir + "/" + agent.CABundleFile
	files := []driver.InitFile{{Path: agent.EngineCADir, Dir: true, Mode: 0o755}}
	for _, f := range []struct {
		name    string
		content []byte
	}{
		{agent.CABundleFile, bundle},
		{agent.CACertFile, ca},
		{agent.JavaStoreFile, java},
		{agent.AptConfFile, fmt.Appendf(nil, "Acquire::https::CAInfo %q;\n", mounted)},
		{agent.WgetConfFile, []byte("ca_certificate=" + mounted + "\n")},
	} {
		files = append(files, driver.InitFile{Path: agent.EngineCADir + "/" + f.name, Mode: 0o644, Content: f.content})
	}
	return files, nil
}

// reviveEngine never fails the caller: without its engine a session still runs commands and file operations.
func (m *Manager) reviveEngine(ctx context.Context, id string) {
	if !m.EngineAvailable() {
		slog.Warn("the session has a Docker engine, but DAIV_SANDBOX_ENGINE_RUNTIME is no longer set", obs.SessionKey, id)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, engineReviveTimeout)
	defer cancel()
	err := m.tryRevive(ctx, id)
	switch {
	case errors.Is(err, driver.ErrNotFound):
		slog.Warn("the session's Docker engine disappeared while starting", obs.SessionKey, id, "error", err)
	case err != nil:
		slog.Error("the session's Docker engine could not be started", obs.SessionKey, id, "error", err)
	}
}

func (m *Manager) tryRevive(ctx context.Context, id string) error {
	key := engineKey(id)
	if m.current(key) != nil {
		return nil
	}
	st, err := m.d.FindEngine(ctx, m.cfg.Node, id)
	switch {
	case errors.Is(err, driver.ErrNotFound):
		if err := m.requireEngineImage(ctx); err != nil {
			return err
		}
		return m.launchEngine(ctx, id)
	case err != nil:
		return err
	case st.Running:
		_, err := m.attach(ctx, key, st.ID, m.sandboxEgress(id), errEngineNotRunning)
		return err
	case !st.WorkspaceShared:
		return m.replaceEngine(ctx, id)
	}
	if st.OOMKilled {
		slog.Warn("the engine had been killed for memory; restarting it", obs.SessionKey, id)
	}
	return m.startEngine(ctx, id, st.ID)
}

// replaceEngine is for an engine that could read stale workspace files; the new one starts without the old one's images.
func (m *Manager) replaceEngine(ctx context.Context, id string) error {
	if err := m.requireEngineImage(ctx); err != nil {
		return err
	}
	slog.Warn("replacing an engine from an older version, with its images, containers and volumes", obs.SessionKey, id)
	if err := m.removeEngine(ctx, id); err != nil {
		return err
	}
	return m.launchEngine(ctx, id)
}

// requireEngineImage fails while the image is missing, and pulls it in the background.
func (m *Manager) requireEngineImage(ctx context.Context) error {
	ok, err := m.d.ImagePresent(ctx, m.cfg.EngineImage)
	if err != nil || ok {
		return err
	}
	if m.enginePulling.CompareAndSwap(false, true) {
		obs.Go("pull the engine image", func() {
			defer m.enginePulling.Store(false)
			m.PullEngineImage(context.WithoutCancel(ctx))
		})
	}
	return errEnginePulling
}

func (m *Manager) stopEngine(ctx context.Context, id string) error {
	m.closeLink(engineKey(id))
	st, err := m.d.FindEngine(ctx, m.cfg.Node, id)
	if err == nil && st.Running {
		err = m.d.StopEngine(ctx, st.ID, m.cfg.StopTimeout)
	}
	if errors.Is(err, driver.ErrNotFound) {
		return nil
	}
	return err
}

func (m *Manager) removeEngine(ctx context.Context, id string) error {
	m.forget(engineKey(id))
	st, err := m.d.FindEngine(ctx, m.cfg.Node, id)
	if err == nil {
		err = m.d.RemoveEngine(ctx, st.ID)
	}
	if errors.Is(err, driver.ErrNotFound) {
		return nil
	}
	return err
}

func (m *Manager) sandboxEgress(id string) streamServer {
	return egressOnly(func(ctx context.Context, c net.Conn) { m.serveEgress(ctx, id, c) })
}

func (m *Manager) engineLink(ctx context.Context, id string) (*link, error) {
	key := engineKey(id)
	if l := m.current(key); l != nil {
		return l, nil
	}
	st, err := m.d.FindEngine(ctx, m.cfg.Node, id)
	switch {
	case errors.Is(err, driver.ErrNotFound), err == nil && !st.Running:
		return nil, errEngineNotRunning
	case err != nil:
		return nil, err
	}
	return m.attach(ctx, key, st.ID, m.sandboxEgress(id), errEngineNotRunning)
}

// spliceEngine joins a sandbox's stream to its own session's engine; it never starts a stopped one.
func (m *Manager) spliceEngine(ctx context.Context, id string, req wire.Request, c net.Conn) {
	var args any
	if req.Op == wire.OpDockerDial {
		dial, ok := dialArgs(req.Args)
		if !ok {
			refuse(c, dial.Port)
			return
		}
		args = dial
	}
	st, err := m.openEngine(ctx, id, req.Op, args)
	if err != nil {
		slog.Debug("a stream to the engine was refused", obs.SessionKey, id, "op", req.Op, "error", err)
		_ = wire.Reply(c, nil, &wire.RemoteError{Code: wire.CodeRefused, Message: "the Docker engine is not reachable"})
		return
	}
	if err := wire.Reply(c, nil, nil); err != nil {
		st.Close()
		return
	}
	wire.Splice(wire.NewDuplex(c), wire.NewDuplex(st))
}

func (m *Manager) openEngine(ctx context.Context, id string, op wire.Op, args any) (*yamux.Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, engineOpenTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		l, err := m.engineLink(ctx, id)
		if err != nil {
			return nil, err
		}
		st, err := wire.Open(ctx, l.sess, op, args)
		if err == nil || !broken(l, err) || attempt == 2 {
			return st, err
		}
		m.drop(engineKey(id), l)
	}
}
