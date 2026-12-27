package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	browserUID        = 1000
	browserUser       = "1000:1000"
	browserCADir      = "/home/browser/.daiv"
	browserCAPath     = browserCADir + "/egress-ca.crt"
	devtoolsPort      = 39222
	launchScript      = "/opt/daiv/launch.py"
	saveTabsScript    = "/opt/daiv/save_tabs.py"
	sandboxDaivDir    = sandboxHome + "/.daiv"
	browserMarker     = sandboxDaivDir + "/browser"
	launchTimeoutExit = 5
	saveTabsTimeout   = 15 * time.Second
	cdpOpenTimeout    = 10 * time.Second

	profileEmpty    = "empty"
	profileRestored = "restored"
	profileReset    = "reset"
)

// launchSlack is how long the node waits for launch.py beyond the timeout it passes it.
var launchSlack = 10 * time.Second

var cdpDialPort = devtoolsPort

// browserReport is what launch.py prints, for a probe and a launch alike.
type browserReport struct {
	BrowserWSPath string   `json:"browser_ws_path"`
	RestoredURLs  []string `json:"restored_urls"`
	Tabs          string   `json:"tabs"`
	Extension     *string  `json:"extension"`
}

func (m *Manager) BrowserAvailable() bool { return m.browserAvailable.Load() }

// ProbeBrowserImage reports the browser available once its image is present, pulling a missing one.
func (m *Manager) ProbeBrowserImage(ctx context.Context) {
	image := m.cfg.BrowserImage
	ok, err := m.d.ImagePresent(ctx, image)
	if err != nil {
		slog.Warn("cannot inspect the browser image, so the node reports no browser", "image", image, "error", err)
		return
	}
	if !ok {
		slog.Info("browser image is not present; pulling it, and reporting no browser until then", "image", image)
		if err := m.d.PullImage(ctx, image); err != nil {
			slog.Error("cannot pull the browser image, so the node reports no browser", "image", image, "error", err)
			return
		}
		slog.Info("pulled the browser image", "image", image)
	}
	m.browserAvailable.Store(true)
}

// StartBrowser follows today's BrowserManager.start; the caller holds the session's lock.
func (m *Manager) StartBrowser(ctx context.Context, id string, req api.BrowserStartRequest, archive []byte) (api.BrowserStartResponse, error) {
	var none api.BrowserStartResponse
	cid, err := m.resolve(id)
	if err != nil {
		return none, err
	}
	st, err := m.d.FindBrowser(ctx, m.cfg.Node, id)
	found := err == nil
	if err != nil && !errors.Is(err, driver.ErrNotFound) {
		return none, err
	}
	if found && st.Running {
		running, err := m.probe(ctx, st.ID)
		if err != nil {
			return none, err
		}
		if running != nil && running.Extension != nil && *running.Extension == extensionPath(req.ExtensionSHA256) {
			return m.reuseBrowser(ctx, id, st, req, running.BrowserWSPath)
		}
		if running != nil {
			if err := m.ensureExtension(ctx, st.ID, req.ExtensionSHA256, archive); err != nil {
				return none, err
			}
			slog.Info("the browser runs another extension; relaunching it", obs.SessionKey, id)
			m.saveTabs(ctx, st.ID)
		}
	}
	reset := false
	if !found {
		if reset, err = m.d.PathExists(ctx, cid, browserMarker); err != nil {
			return none, notFound(err)
		}
		if st, err = m.createBrowser(ctx, id, req); err != nil {
			return none, err
		}
	}
	rep, err := m.launchBrowser(ctx, id, cid, st, !found, req, archive)
	if err != nil {
		if !found {
			m.discardBrowser(ctx, id, st.ID)
		}
		return none, err
	}
	profile := profileRestored
	switch {
	case reset || rep.Tabs == "unreadable":
		profile = profileReset
	case !found:
		profile = profileEmpty
	}
	resp := api.BrowserStartResponse{
		Started: true, Profile: profile, RestoredURLs: append([]string{}, rep.RestoredURLs...),
		DevtoolsPort: devtoolsPort, BrowserWSPath: rep.BrowserWSPath,
	}
	m.mu.Lock()
	if m.browserStarts == nil {
		m.browserStarts = map[string]api.BrowserStartResponse{}
	}
	m.browserStarts[id] = resp
	m.mu.Unlock()
	slog.Info("started the browser", obs.SessionKey, id, "profile", profile)
	return resp, nil
}

// reuseBrowser answers for a browser already running the extension, linking to it again after a node restart.
func (m *Manager) reuseBrowser(ctx context.Context, id string, st driver.BrowserState, req api.BrowserStartRequest, wsPath string) (api.BrowserStartResponse, error) {
	m.applyLimits(ctx, st, req)
	if _, err := m.browserLink(ctx, id); err != nil {
		return api.BrowserStartResponse{}, err
	}
	resp := api.BrowserStartResponse{Profile: profileRestored, RestoredURLs: []string{}, DevtoolsPort: devtoolsPort, BrowserWSPath: wsPath}
	m.mu.Lock()
	if known, ok := m.browserStarts[id]; ok {
		resp.Profile, resp.RestoredURLs = known.Profile, known.RestoredURLs
	}
	m.mu.Unlock()
	return resp, nil
}

func (m *Manager) createBrowser(ctx context.Context, id string, req api.BrowserStartRequest) (driver.BrowserState, error) {
	spec := driver.BrowserSpec{
		Image: m.cfg.BrowserImage, Node: m.cfg.Node, Runtime: m.cfg.Runtime, SessionID: id,
		MemoryBytes: req.MemoryBytes, NanoCPUs: nanoCPUs(req.Cpus), PidsLimit: m.browserPidsLimit(req.MemoryBytes),
		InitFiles: []driver.InitFile{{Path: agentRunDir, Dir: true, Mode: 0o700, UID: browserUID, GID: browserUID}},
	}
	if m.cfg.AgentDelivery == DeliveryVolume {
		spec.AgentVolume = m.cfg.AgentVolume
	} else {
		spec.InitFiles = append(spec.InitFiles,
			driver.InitFile{Path: driver.BrowserAgentDir, Dir: true, Mode: 0o755},
			driver.InitFile{Path: driver.BrowserAgentPath, Mode: 0o555, Content: m.cfg.AgentBinary})
	}
	bid, err := m.d.CreateBrowser(ctx, spec)
	if errors.Is(err, driver.ErrImageUnavailable) {
		slog.Warn("creating the browser failed: image unavailable", obs.SessionKey, id, "error", err)
		return driver.BrowserState{}, detailError(http.StatusServiceUnavailable, "browser image unavailable")
	}
	return driver.BrowserState{ID: bid, MemoryBytes: spec.MemoryBytes, NanoCPUs: spec.NanoCPUs}, err
}

func (m *Manager) launchBrowser(ctx context.Context, id, cid string, st driver.BrowserState, created bool, req api.BrowserStartRequest, archive []byte) (browserReport, error) {
	if err := m.ensureExtension(ctx, st.ID, req.ExtensionSHA256, archive); err != nil {
		return browserReport{}, err
	}
	ca, err := m.stageCA(ctx, id, st.ID)
	if err != nil {
		return browserReport{}, err
	}
	if st.Running {
		_, err = m.browserLink(ctx, id)
	} else if err = m.d.StartBrowser(ctx, st.ID); err == nil {
		err = m.waitBrowserAgent(ctx, id, st.ID)
	}
	if err != nil {
		return browserReport{}, err
	}
	if !created {
		m.applyLimits(ctx, st, req)
	}
	rep, err := m.launch(ctx, st.ID, req.ExtensionSHA256, ca)
	if err != nil {
		return rep, err
	}
	m.writeMarker(ctx, cid)
	return rep, nil
}

func (m *Manager) discardBrowser(ctx context.Context, id, bid string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	m.forget(browserKey(id))
	if err := m.d.RemoveBrowser(ctx, bid); err != nil && !errors.Is(err, driver.ErrNotFound) {
		slog.Error("removing the failed browser failed", obs.SessionKey, id, "error", err)
	}
}

// applyLimits needs a running browser: runsc refuses to update a stopped one.
func (m *Manager) applyLimits(ctx context.Context, st driver.BrowserState, req api.BrowserStartRequest) {
	nano := nanoCPUs(req.Cpus)
	if st.MemoryBytes == req.MemoryBytes && st.NanoCPUs == nano {
		return
	}
	if err := m.d.UpdateBrowser(ctx, st.ID, req.MemoryBytes, nano, m.browserPidsLimit(req.MemoryBytes)); err != nil {
		slog.Warn("could not apply new limits to the browser", "browser", st.ID, "error", err)
	}
}

func (m *Manager) ensureExtension(ctx context.Context, bid, digest string, archive []byte) error {
	ok, err := m.d.PathExists(ctx, bid, extensionPath(digest)+"/manifest.json")
	if err != nil || ok {
		return err
	}
	if archive == nil {
		return detailError(http.StatusPreconditionFailed, "extension missing")
	}
	if sum := sha256.Sum256(archive); hex.EncodeToString(sum[:]) != digest {
		return extensionInvalid("extension archive does not match extension_sha256")
	}
	files, err := extensionFiles(archive, digest)
	if err != nil {
		return err
	}
	return m.d.CopyFiles(ctx, bid, files)
}

func (m *Manager) stageCA(ctx context.Context, id, bid string) (bool, error) {
	if m.store == nil || m.cfg.CACertFile == "" {
		return false, nil
	}
	if _, ok := m.store.Get(id); !ok {
		return false, nil
	}
	pem, err := os.ReadFile(m.cfg.CACertFile)
	if err != nil {
		return false, fmt.Errorf("node: egress CA: %w", err)
	}
	return true, m.d.CopyFiles(ctx, bid, []driver.InitFile{
		{Path: browserCADir, Dir: true, Mode: 0o755, UID: browserUID, GID: browserUID},
		{Path: browserCAPath, Mode: 0o644, UID: browserUID, GID: browserUID, Content: pem},
	})
}

func (m *Manager) probe(ctx context.Context, bid string) (*browserReport, error) {
	code, stdout, _, err := m.d.ExecAs(ctx, bid, browserUser, []string{"python3", "-I", launchScript, "--probe"})
	if err != nil || code != 0 {
		return nil, err
	}
	var rep browserReport
	if json.Unmarshal(stdout, &rep) != nil || rep.BrowserWSPath == "" {
		return nil, nil //nolint:nilerr // an unreadable report means no usable browser
	}
	return &rep, nil
}

// launch times launch.py on the host clock: its own timeout, plus launchSlack.
func (m *Manager) launch(ctx context.Context, bid, digest string, ca bool) (browserReport, error) {
	t := m.cfg.BrowserStartTimeout
	argv := []string{
		"python3", "-I", launchScript, "--extension", extensionPath(digest), "--timeout", strconv.FormatFloat(t.Seconds(), 'f', -1, 64),
	}
	if ca {
		argv = append(argv, "--ca", browserCAPath)
	}
	lctx, cancel := context.WithTimeout(ctx, t+launchSlack)
	defer cancel()
	code, stdout, stderr, err := m.d.ExecAs(lctx, bid, browserUser, argv)
	var rep browserReport
	switch {
	case err != nil && ctx.Err() == nil && lctx.Err() != nil, err == nil && code == launchTimeoutExit:
		slog.Warn("browser did not become ready in time", "browser", bid, "stderr", logTail(stderr))
		return rep, detailError(http.StatusServiceUnavailable, "browser not ready in time")
	case err != nil:
		return rep, err
	case code != 0:
		return rep, fmt.Errorf("node: browser launch exited %d: %s", code, logTail(stderr))
	}
	if json.Unmarshal(stdout, &rep) != nil || rep.BrowserWSPath == "" {
		return rep, fmt.Errorf("node: browser launch reported no DevTools endpoint: %s", logTail(stdout))
	}
	return rep, nil
}

func (m *Manager) writeMarker(ctx context.Context, cid string) {
	err := m.d.CopyFiles(ctx, cid, []driver.InitFile{
		{Path: sandboxDaivDir, Dir: true, Mode: 0o755, UID: m.cfg.RunUID, GID: m.cfg.RunGID},
		{Path: browserMarker, Mode: 0o644, UID: m.cfg.RunUID, GID: m.cfg.RunGID},
	})
	if err != nil {
		slog.Warn("could not write the browser marker into the sandbox", "container", cid, "error", err)
	}
}

// saveTabs saves the open tabs and closes Chromium; it never fails the caller.
func (m *Manager) saveTabs(ctx context.Context, bid string) []string {
	ctx, cancel := context.WithTimeout(ctx, saveTabsTimeout)
	defer cancel()
	_, stdout, stderr, err := m.d.ExecAs(ctx, bid, browserUser, []string{"python3", "-I", saveTabsScript, "--close"})
	if len(stderr) > 0 {
		slog.Info("closing the browser printed to stderr", "browser", bid, "stderr", logTail(stderr))
	}
	var out struct {
		SavedURLs []any `json:"saved_urls"`
	}
	if err == nil {
		err = json.Unmarshal(stdout, &out)
	}
	saved := []string{}
	if err != nil {
		slog.Warn("could not save the open tabs of the browser", "browser", bid, "error", err)
		return saved
	}
	for _, url := range out.SavedURLs {
		if s, ok := url.(string); ok {
			saved = append(saved, s)
		}
	}
	return saved
}

// StopBrowser saves the tabs of a running browser unless forced, then stops it, or removes it when forced.
// A session or browser that is gone answers empty values.
func (m *Manager) StopBrowser(ctx context.Context, id string, force bool) (api.BrowserStopResponse, error) {
	m.closeTunnels(id)
	resp := api.BrowserStopResponse{SavedURLs: []string{}}
	m.mu.Lock()
	delete(m.browserStarts, id)
	m.mu.Unlock()
	if _, err := m.resolve(id); err != nil {
		return resp, nil
	}
	defer m.forget(browserKey(id))
	st, err := m.d.FindBrowser(ctx, m.cfg.Node, id)
	if errors.Is(err, driver.ErrNotFound) {
		return resp, nil
	}
	if err != nil {
		return resp, err
	}
	resp.OOMKilled = st.OOMKilled
	if st.Running && !force {
		resp.SavedURLs = m.saveTabs(ctx, st.ID)
	}
	if force {
		err = m.d.RemoveBrowser(ctx, st.ID)
	} else {
		err = m.d.StopBrowser(ctx, st.ID, m.cfg.StopTimeout)
	}
	if st.OOMKilled {
		slog.Warn("the browser had been killed for memory", obs.SessionKey, id)
	}
	if errors.Is(err, driver.ErrNotFound) {
		err = nil
	}
	return resp, err
}

func (m *Manager) OpenCDP(ctx context.Context, id string) (net.Conn, error) {
	l, err := m.browserLink(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, cdpOpenTimeout)
	defer cancel()
	st, err := wire.Open(ctx, l.sess, wire.OpDial, wire.DialArgs{Port: cdpDialPort})
	if err != nil {
		return nil, err
	}
	return st, nil
}

func (m *Manager) trackTunnel(id string, cancel context.CancelFunc) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnels == nil {
		m.tunnels = map[string]map[uint64]context.CancelFunc{}
	}
	if m.tunnels[id] == nil {
		m.tunnels[id] = map[uint64]context.CancelFunc{}
	}
	m.tunnelSeq++
	m.tunnels[id][m.tunnelSeq] = cancel
	return m.tunnelSeq
}

func (m *Manager) untrackTunnel(id string, key uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tunnels[id], key)
	if len(m.tunnels[id]) == 0 {
		delete(m.tunnels, id)
	}
	if _, ok := m.activity[id]; ok {
		m.activity[id] = m.now()
	}
}

func (m *Manager) hasTunnels(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.tunnels[id]) > 0
}

func (m *Manager) closeTunnels(id string) {
	m.mu.Lock()
	cancels := m.tunnels[id]
	delete(m.tunnels, id)
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func nanoCPUs(cpus float64) int64 { return int64(min(cpus*1e9, maxNanoCPUs)) }

// One per MiB covers Chromium on cross-site pages (B14: about 0.8 threads per MiB) until its memory runs out.
func (m *Manager) browserPidsLimit(memoryBytes int64) int64 {
	return max(m.cfg.BrowserPidsLimit, memoryBytes>>20)
}

func logTail(b []byte) []byte { return bytes.TrimSpace(b[max(0, len(b)-1024):]) }
