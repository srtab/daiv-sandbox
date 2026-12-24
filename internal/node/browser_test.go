package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
)

const (
	testBrowserImage = "ghcr.io/srtab/daiv-sandbox-browser:0.6.0"
	probeArgv        = "ExecAs python3 -I /opt/daiv/launch.py --probe"
	saveTabsArgv     = "ExecAs python3 -I /opt/daiv/save_tabs.py --close"
	markerPath       = "/home/daiv-sandbox/.daiv/browser"
	browserCAFile    = "/home/browser/.daiv/egress-ca.crt"
)

func withBrowser(cfg Config) Config {
	cfg.BrowserImage, cfg.BrowserStartTimeout, cfg.BrowserPidsLimit = testBrowserImage, 20*time.Second, 576
	return cfg
}

type testExtension struct {
	archive []byte
	digest  string
}

func newExtension(t *testing.T, tag string) testExtension {
	t.Helper()
	archive := zipOf(t, zipMember{name: "manifest.json", content: `{"name":"` + tag + `"}`}, zipMember{name: "bg.js", content: tag})
	sum := sha256.Sum256(archive)
	return testExtension{archive: archive, digest: hex.EncodeToString(sum[:])}
}

func (e testExtension) path() string { return "/opt/daiv/extension/" + e.digest }

func (e testExtension) req(memory int64, cpus float64) api.BrowserStartRequest {
	return api.BrowserStartRequest{MemoryBytes: memory, Cpus: cpus, ExtensionSHA256: e.digest}
}

func (e testExtension) launchArgv() string {
	return "ExecAs python3 -I /opt/daiv/launch.py --extension " + e.path() + " --timeout 20"
}

func mustStartBrowser(t *testing.T, m *Manager, id string, req api.BrowserStartRequest, archive []byte) api.BrowserStartResponse {
	t.Helper()
	resp, err := m.StartBrowser(testCtx(t), id, req, archive)
	if err != nil {
		t.Fatalf("StartBrowser: %v", err)
	}
	return resp
}

func wantHTTPError(t *testing.T, err error, status int, detail string) {
	t.Helper()
	var he *httpError
	if !errors.As(err, &he) || he.status != status || he.detail != detail {
		t.Fatalf("error %v, want %d %q", err, status, detail)
	}
}

func startResponse(started bool, profile string, urls ...string) api.BrowserStartResponse {
	return api.BrowserStartResponse{
		Started: started, Profile: profile, RestoredURLs: append([]string{}, urls...), DevtoolsPort: 39222, BrowserWSPath: fakeWSPath,
	}
}

func wantStart(t *testing.T, got, want api.BrowserStartResponse) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("start response:\n got %+v\nwant %+v", got, want)
	}
}

// execsSince lists the ExecAs calls journalled after the first n entries.
func execsSince(f *fakeDriver, n int) []string {
	var out []string
	for _, op := range f.journal()[n:] {
		if strings.HasPrefix(op, "ExecAs ") {
			out = append(out, op)
		}
	}
	return out
}

func lastLaunch(t *testing.T, f *fakeDriver) string {
	t.Helper()
	ops := f.journal()
	for i := len(ops) - 1; i >= 0; i-- {
		if strings.Contains(ops[i], "launch.py --extension") {
			return ops[i]
		}
	}
	t.Fatal("no launch")
	return ""
}

func browserStartForm(t *testing.T, request string, archive []byte) form {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	if err := w.WriteField("request", request); err != nil {
		t.Fatal(err)
	}
	if archive != nil {
		fw, err := w.CreateFormFile("extension_archive", "extension.zip")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(archive); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return form{ctype: w.FormDataContentType(), data: b.Bytes()}
}

func requestJSON(t *testing.T, req api.BrowserStartRequest) string {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newBrowserAPI(t *testing.T, cfg Config) *apiRig {
	t.Helper()
	a := newAPI(t, cfg)
	a.f.set(func(f *fakeDriver) { f.images[cfg.BrowserImage] = true })
	a.m.ProbeBrowserImage(testCtx(t))
	if !a.m.BrowserAvailable() {
		t.Fatal("browser not available after a probe that found the image")
	}
	return a
}

func TestStartBrowserFirstThenAgain(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	id, _ := create(t, m, api.StartSessionRequest{})
	ext := newExtension(t, "a")

	wantStart(t, mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive), startResponse(true, "empty"))
	c := f.browserOf(id)
	want := driver.BrowserSpec{
		Image: testBrowserImage, Node: "node-a", Runtime: "runsc", SessionID: id, MemoryBytes: minBrowserMemory,
		NanoCPUs: 1_000_000_000, PidsLimit: 576, AgentVolume: "daiv-sandbox-agent-test",
		InitFiles: []driver.InitFile{{Path: "/run/daiv-agent", Dir: true, Mode: 0o700, UID: 1000, GID: 1000}},
	}
	if !reflect.DeepEqual(*c.browser, want) {
		t.Fatalf("browser spec:\n got %+v\nwant %+v", *c.browser, want)
	}
	if _, ok := f.fileOf(c.id, ext.path()+"/manifest.json"); !ok || !c.running || c.extension != ext.path() {
		t.Fatalf("browser after the first start: running %v, extension %q", c.running, c.extension)
	}
	if got := lastLaunch(t, f); got != ext.launchArgv() {
		t.Fatalf("launch %q, want %q", got, ext.launchArgv())
	}

	n := len(f.journal())
	wantStart(t, mustStartBrowser(t, m, id, ext.req(512<<20, 1.5), nil), startResponse(false, "empty"))
	if c.memory != 512<<20 || c.cpus != 1_500_000_000 || c.pids != 576 {
		t.Fatalf("limits after the second start: %d bytes, %d nano CPUs, %d pids", c.memory, c.cpus, c.pids)
	}
	if got := execsSince(f, n); !slices.Equal(got, []string{probeArgv}) {
		t.Fatalf("second start ran %q, want only the probe", got)
	}
	if f.browserOf(id) != c || f.read(func(f *fakeDriver) int { return len(f.created) }) != 2 {
		t.Fatal("the second start created a container")
	}
	mustStartBrowser(t, m, id, ext.req(2<<30, 1), nil)
	if c.memory != 2<<30 || c.pids != 2048 {
		t.Fatalf("limits after a start with 2 GiB: %d bytes, %d pids", c.memory, c.pids)
	}
}

func TestBrowserPidsLimitFollowsMemory(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	for memory, want := range map[int64]int64{minBrowserMemory: 576, 576 << 20: 576, 1 << 30: 1024, 3 << 30: 3072} {
		id, _ := create(t, m, api.StartSessionRequest{})
		ext := newExtension(t, "a")
		mustStartBrowser(t, m, id, ext.req(memory, 1), ext.archive)
		if got := f.browserOf(id).browser.PidsLimit; got != want {
			t.Errorf("%d bytes: pids limit %d, want %d", memory, got, want)
		}
	}
}

func TestStartBrowserOtherExtensionRelaunches(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	id, _ := create(t, m, api.StartSessionRequest{})
	a, b := newExtension(t, "a"), newExtension(t, "b")
	mustStartBrowser(t, m, id, a.req(minBrowserMemory, 1), a.archive)
	c := f.browserOf(id)
	tabs := []string{"https://one.test/", "https://two.test/"}
	f.set(func(*fakeDriver) { c.tabs = tabs })

	n := len(f.journal())
	wantStart(t, mustStartBrowser(t, m, id, b.req(minBrowserMemory, 1), b.archive), startResponse(true, "restored", tabs...))
	if got, want := execsSince(f, n), []string{probeArgv, saveTabsArgv, b.launchArgv()}; !slices.Equal(got, want) {
		t.Fatalf("relaunch ran\n %q\nwant\n %q", got, want)
	}
	if f.browserOf(id) != c || c.extension != b.path() {
		t.Fatalf("relaunch: same container %v, extension %q", f.browserOf(id) == c, c.extension)
	}
}

func TestStartBrowserMissingArchive412KeepsRunning(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	id, _ := create(t, m, api.StartSessionRequest{})
	a, b := newExtension(t, "a"), newExtension(t, "b")
	mustStartBrowser(t, m, id, a.req(minBrowserMemory, 1), a.archive)
	n := len(f.journal())

	_, err := m.StartBrowser(testCtx(t), id, b.req(minBrowserMemory, 1), nil)
	wantHTTPError(t, err, http.StatusPreconditionFailed, "extension missing")
	c := f.browserOf(id)
	if c == nil || !c.running || !c.launched || c.extension != a.path() {
		t.Fatal("a 412 disturbed the running browser")
	}
	if got := execsSince(f, n); !slices.Equal(got, []string{probeArgv}) {
		t.Fatalf("a 412 ran %q, want only the probe", got)
	}
}

func TestStartBrowserBadDigestOrZip422(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	a, b := newExtension(t, "a"), newExtension(t, "b")
	notZip := []byte("not a zip")
	sum := sha256.Sum256(notZip)
	cases := []struct {
		name    string
		req     api.BrowserStartRequest
		archive []byte
		detail  string
	}{
		{"digest mismatch", b.req(minBrowserMemory, 1), a.archive, "extension archive does not match extension_sha256"},
		{"not a zip", api.BrowserStartRequest{MemoryBytes: minBrowserMemory, Cpus: 1, ExtensionSHA256: hex.EncodeToString(sum[:])},
			notZip, "extension archive is not a zip file"},
	}
	for _, tc := range cases {
		t.Run(tc.name+" new container", func(t *testing.T) {
			id, _ := create(t, m, api.StartSessionRequest{})
			_, err := m.StartBrowser(testCtx(t), id, tc.req, tc.archive)
			wantHTTPError(t, err, http.StatusUnprocessableEntity, tc.detail)
			if f.browserOf(id) != nil {
				t.Fatal("the new browser container was kept")
			}
		})
		t.Run(tc.name+" running browser", func(t *testing.T) {
			id, _ := create(t, m, api.StartSessionRequest{})
			mustStartBrowser(t, m, id, a.req(minBrowserMemory, 1), a.archive)
			_, err := m.StartBrowser(testCtx(t), id, tc.req, tc.archive)
			wantHTTPError(t, err, http.StatusUnprocessableEntity, tc.detail)
			if c := f.browserOf(id); c == nil || !c.launched || c.extension != a.path() {
				t.Fatal("a 422 disturbed the running browser")
			}
		})
	}
}

func TestStartBrowserNotReady503RemovesNewContainer(t *testing.T) {
	t.Run("exit 5", func(t *testing.T) {
		a := newBrowserAPI(t, withBrowser(testConfig()))
		id := a.createSession(api.StartSessionRequest{})
		ext := newExtension(t, "a")
		a.f.set(func(f *fakeDriver) { f.launchExit = 5 })
		raw := a.expect(503, "POST", "/session/"+id+"/browser/", browserStartForm(t, requestJSON(t, ext.req(minBrowserMemory, 1)), ext.archive))
		if d := detailOf(t, raw); d != "browser not ready in time" {
			t.Fatalf("detail %q", d)
		}
		if a.f.browserOf(id) != nil {
			t.Fatal("the new browser container was kept")
		}
	})
	t.Run("launch deadline", func(t *testing.T) {
		old := launchSlack
		launchSlack = 50 * time.Millisecond
		t.Cleanup(func() { launchSlack = old })
		cfg := withBrowser(testConfig())
		cfg.BrowserStartTimeout = 50 * time.Millisecond
		a := newBrowserAPI(t, cfg)
		id := a.createSession(api.StartSessionRequest{})
		ext := newExtension(t, "a")
		a.f.set(func(f *fakeDriver) { f.launchDelay = time.Minute })
		begin := time.Now()
		raw := a.expect(503, "POST", "/session/"+id+"/browser/", browserStartForm(t, requestJSON(t, ext.req(minBrowserMemory, 1)), ext.archive))
		if d := detailOf(t, raw); d != "browser not ready in time" {
			t.Fatalf("detail %q", d)
		}
		if took := time.Since(begin); took > 10*time.Second {
			t.Fatalf("the start took %v", took)
		}
		if got := lastLaunch(t, a.f); !strings.HasSuffix(got, " --timeout 0.05") {
			t.Fatalf("launch %q", got)
		}
		if a.f.browserOf(id) != nil {
			t.Fatal("the new browser container was kept")
		}
	})
}

func TestStartBrowserLaunchFailure500(t *testing.T) {
	a := newBrowserAPI(t, withBrowser(testConfig()))
	id := a.createSession(api.StartSessionRequest{})
	ext := newExtension(t, "a")
	a.f.set(func(f *fakeDriver) { f.launchExit = 1 })
	raw := a.expect(500, "POST", "/session/"+id+"/browser/", browserStartForm(t, requestJSON(t, ext.req(minBrowserMemory, 1)), ext.archive))
	if d := detailOf(t, raw); d != "browser failed to start" {
		t.Fatalf("detail %q", d)
	}
	if a.f.browserOf(id) != nil {
		t.Fatal("the new browser container was kept")
	}
}

func TestLogTailKeepsTheEnd(t *testing.T) {
	stderr := []byte("first line\n" + strings.Repeat("x", 2048) + "\nChromium exited: the cause\n")
	got := logTail(stderr)
	if want := bytes.TrimSpace(stderr[len(stderr)-1024:]); !bytes.Equal(got, want) {
		t.Fatalf("logTail kept %d bytes ending %q, want the last KiB ending %q", len(got), got[max(0, len(got)-40):], want[len(want)-40:])
	}
	if got := logTail([]byte("  short \n")); string(got) != "short" {
		t.Fatalf("logTail of a short log = %q", got)
	}
}

func TestStartBrowserResetWhenMarkerButNoContainer(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	id, _ := create(t, m, api.StartSessionRequest{})
	ext := newExtension(t, "a")
	mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive)
	if err := f.RemoveBrowser(testCtx(t), f.browserOf(id).id); err != nil {
		t.Fatal(err)
	}
	wantStart(t, mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive), startResponse(true, "reset"))
}

func TestStartBrowserUnreadableTabsReset(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	id, _ := create(t, m, api.StartSessionRequest{})
	ext := newExtension(t, "a")
	f.set(func(f *fakeDriver) { f.unreadableTabs = true })
	wantStart(t, mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive), startResponse(true, "reset"))
}

func TestStartBrowserCAOnlyWithEgress(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	rig.m.cfg = withBrowser(rig.m.cfg)
	ext := newExtension(t, "a")
	for name, policy := range map[string]*api.EgressConfigRequest{"egress": allowAll(), "no egress": nil} {
		t.Run(name, func(t *testing.T) {
			id, _ := create(t, rig.m, api.StartSessionRequest{Egress: policy})
			mustStartBrowser(t, rig.m, id, ext.req(minBrowserMemory, 1), ext.archive)
			bid := rig.f.browserOf(id).id
			ca, hasCA := rig.f.fileOf(bid, browserCAFile)
			launch := lastLaunch(t, rig.f)
			if policy == nil {
				if hasCA || strings.Contains(launch, "--ca") {
					t.Fatalf("CA staged without egress: file %v, launch %q", hasCA, launch)
				}
				return
			}
			dir, hasDir := rig.f.fileOf(bid, "/home/browser/.daiv")
			if !hasCA || ca.Dir || ca.Mode != 0o644 || ca.UID != 1000 || ca.GID != 1000 || !bytes.Equal(ca.Content, rig.ca) {
				t.Fatalf("CA file %+v (present %v)", ca, hasCA)
			}
			if !hasDir || !dir.Dir || dir.Mode != 0o755 || dir.UID != 1000 || dir.GID != 1000 {
				t.Fatalf("CA directory %+v (present %v)", dir, hasDir)
			}
			if want := ext.launchArgv() + " --ca " + browserCAFile; launch != want {
				t.Fatalf("launch %q, want %q", launch, want)
			}
		})
	}
}

func TestStartBrowserWritesMarker(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	ext := newExtension(t, "a")
	id, cid := create(t, m, api.StartSessionRequest{})
	mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive)
	marker, ok := f.fileOf(cid, markerPath)
	if !ok || marker.Dir || marker.Mode != 0o644 || marker.UID != m.cfg.RunUID || marker.GID != m.cfg.RunGID || len(marker.Content) != 0 {
		t.Fatalf("marker %+v (present %v)", marker, ok)
	}
	dir, ok := f.fileOf(cid, "/home/daiv-sandbox/.daiv")
	if !ok || !dir.Dir || dir.Mode != 0o755 || dir.UID != m.cfg.RunUID || dir.GID != m.cfg.RunGID {
		t.Fatalf("marker directory %+v (present %v)", dir, ok)
	}

	t.Run("failure only logged", func(t *testing.T) {
		id, cid := create(t, m, api.StartSessionRequest{})
		f.set(func(f *fakeDriver) { f.containers[cid].copyErr = errors.New("disk full") })
		wantStart(t, mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive), startResponse(true, "empty"))
	})
}

func TestStartBrowserAfterNodeRestart(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	id, _ := create(t, m, api.StartSessionRequest{})
	ext := newExtension(t, "a")
	mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive)

	restarted := NewManager(m.cfg, f, openStore(t), nil)
	wantStart(t, mustStartBrowser(t, restarted, id, ext.req(minBrowserMemory, 1), nil), startResponse(false, "restored"))
	if restarted.current(browserKey(id)) == nil {
		t.Fatal("the restarted node did not link to the running browser")
	}
}

func TestStopBrowser(t *testing.T) {
	m, f := newTestManager(t, withBrowser(testConfig()))
	ctx := testCtx(t)
	id, _ := create(t, m, api.StartSessionRequest{})
	ext := newExtension(t, "a")
	empty := api.BrowserStopResponse{SavedURLs: []string{}}

	mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive)
	c := f.browserOf(id)
	tabs := []string{"https://one.test/", "https://two.test/"}
	f.set(func(*fakeDriver) { c.tabs = tabs })
	resp, err := m.StopBrowser(ctx, id, false)
	if err != nil || !reflect.DeepEqual(resp, api.BrowserStopResponse{SavedURLs: tabs}) {
		t.Fatalf("plain stop = %+v, %v", resp, err)
	}
	if f.browserOf(id) != c || c.running || m.current(browserKey(id)) != nil {
		t.Fatalf("after a plain stop: kept %v, running %v, link %v", f.browserOf(id) == c, c.running, m.current(browserKey(id)) != nil)
	}
	wantStart(t, mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), nil), startResponse(true, "restored", tabs...))

	f.set(func(*fakeDriver) { c.oomKilled = true })
	n := len(f.journal())
	resp, err = m.StopBrowser(ctx, id, true)
	if err != nil || !reflect.DeepEqual(resp, api.BrowserStopResponse{SavedURLs: []string{}, OOMKilled: true}) {
		t.Fatalf("forced stop = %+v, %v", resp, err)
	}
	if f.browserOf(id) != nil || m.current(browserKey(id)) != nil {
		t.Fatal("a forced stop kept the browser or its link")
	}
	if got := execsSince(f, n); len(got) != 0 {
		t.Fatalf("a forced stop ran %q", got)
	}
	wantStart(t, mustStartBrowser(t, m, id, ext.req(minBrowserMemory, 1), ext.archive), startResponse(true, "reset"))
	if _, err := m.StopBrowser(ctx, id, true); err != nil {
		t.Fatal(err)
	}

	for name, sid := range map[string]string{
		"no browser":      id,
		"unknown session": sessionid.Format("node-a", randomContainerID()),
		"another node":    sessionid.Format("node-b", randomContainerID()),
		"malformed":       "not-an-id",
	} {
		resp, err := m.StopBrowser(ctx, sid, false)
		if err != nil || !reflect.DeepEqual(resp, empty) {
			t.Errorf("%s: stop = %+v, %v", name, resp, err)
		}
	}
}

func TestCloseSessionStopsBrowserFirst(t *testing.T) {
	a := newBrowserAPI(t, withBrowser(testConfig()))
	ext := newExtension(t, "a")
	start := func() string {
		id := a.createSession(api.StartSessionRequest{})
		a.expect(200, "POST", "/session/"+id+"/browser/", browserStartForm(t, requestJSON(t, ext.req(minBrowserMemory, 1)), ext.archive))
		return id
	}

	id := start()
	n := len(a.f.journal())
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if got, want := a.f.journal()[n:], []string{saveTabsArgv, "StopBrowser", "Stop"}; !slices.Equal(got, want) {
		t.Fatalf("plain close ran %q, want %q", got, want)
	}
	if c := a.f.browserOf(id); c == nil || c.running {
		t.Fatal("a plain close did not stop and keep the browser")
	}

	id = start()
	n = len(a.f.journal())
	a.expect(204, "DELETE", "/session/"+id+"/?force=true", nil)
	if got, want := a.f.journal()[n:], []string{"RemoveBrowser", "Remove"}; !slices.Equal(got, want) {
		t.Fatalf("forced close ran %q, want %q", got, want)
	}
	if a.f.browserOf(id) != nil || a.f.container(a.cid(id)) != nil {
		t.Fatal("a forced close kept the browser or the sandbox")
	}
}

func TestBrowserCapabilities(t *testing.T) {
	ext := newExtension(t, "a")
	caps := func(a *apiRig) string {
		return strings.TrimSpace(string(a.expect(200, "GET", "/-/capabilities/", nil, withKey(""))))
	}
	start := func(a *apiRig, id string) []byte {
		return a.expect(503, "POST", "/session/"+id+"/browser/", browserStartForm(a.t, requestJSON(a.t, ext.req(minBrowserMemory, 1)), ext.archive))
	}

	t.Run("image present", func(t *testing.T) {
		a := newAPI(t, withBrowser(testConfig()))
		if got := caps(a); got != `{"browser":false,"docker":false}` {
			t.Fatalf("capabilities before the probe = %s", got)
		}
		a.f.set(func(f *fakeDriver) { f.images[testBrowserImage] = true })
		a.m.ProbeBrowserImage(testCtx(t))
		if got := caps(a); got != `{"browser":true,"docker":false}` || len(a.f.pulls) != 0 {
			t.Fatalf("capabilities = %s after %d pulls", got, len(a.f.pulls))
		}
	})

	t.Run("pull fails", func(t *testing.T) {
		a := newAPI(t, withBrowser(testConfig()))
		a.f.set(func(f *fakeDriver) { f.pullErr = errors.New("registry down") })
		a.m.ProbeBrowserImage(testCtx(t))
		if got := caps(a); got != `{"browser":false,"docker":false}` || !slices.Equal(a.f.pulls, []string{testBrowserImage}) {
			t.Fatalf("capabilities = %s after pulls %v", got, a.f.pulls)
		}
		id := a.createSession(api.StartSessionRequest{})
		if d := detailOf(t, start(a, id)); d != "browser image unavailable" {
			t.Fatalf("detail %q", d)
		}
	})

	t.Run("image gone at create", func(t *testing.T) {
		a := newBrowserAPI(t, withBrowser(testConfig()))
		a.f.set(func(f *fakeDriver) {
			delete(f.images, testBrowserImage)
			f.pullErr = errors.New("registry down")
		})
		id := a.createSession(api.StartSessionRequest{})
		if d := detailOf(t, start(a, id)); d != "browser image unavailable" {
			t.Fatalf("detail %q", d)
		}
		if a.f.browserOf(id) != nil {
			t.Fatal("a browser container exists without its image")
		}
	})
}

func pointCDPAt(t *testing.T, port int) {
	t.Helper()
	old := cdpDialPort
	cdpDialPort = port
	t.Cleanup(func() { cdpDialPort = old })
}

// cdpRig is an API with a session whose fake browser is running, and CDP pointed at an echo listener.
func cdpRig(t *testing.T) (*apiRig, string) {
	t.Helper()
	a := newAPI(t, testConfig())
	port, _ := echoListener(t, "127.0.0.1:0")
	pointCDPAt(t, port)
	id := a.createSession(api.StartSessionRequest{})
	startFakeBrowser(t, a.m, a.f, id)
	return a, id
}

func (a *apiRig) dialCDP(id, key string) (*websocket.Conn, *http.Response, error) {
	a.t.Helper()
	header := http.Header{}
	if key != "" {
		header.Set("X-API-Key", key)
	}
	url := "ws" + strings.TrimPrefix(a.url, "http") + "/session/" + id + "/browser/cdp"
	c, resp, err := websocket.Dial(testCtx(a.t), url, &websocket.DialOptions{HTTPHeader: header})
	if c != nil {
		c.SetReadLimit(-1)
		a.t.Cleanup(func() { c.CloseNow() })
	}
	return c, resp, err
}

func (a *apiRig) openCDP(id string) *websocket.Conn {
	a.t.Helper()
	c, _, err := a.dialCDP(id, testKey)
	if err != nil {
		a.t.Fatalf("dialing the CDP tunnel of %s: %v", id, err)
	}
	return c
}

// cdpEcho sends payload as one binary message and reads it back from the echo listener.
func cdpEcho(t *testing.T, c *websocket.Conn, payload []byte) {
	t.Helper()
	ctx := testCtx(t)
	sent := make(chan error, 1)
	go func() { sent <- c.Write(ctx, websocket.MessageBinary, payload) }()
	var got []byte
	for len(got) < len(payload) {
		typ, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("reading the echo after %d bytes: %v", len(got), err)
		}
		if typ != websocket.MessageBinary || len(msg) > 32<<10 {
			t.Fatalf("echo message of type %v and %d bytes", typ, len(msg))
		}
		got = append(got, msg...)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("echo of %d bytes differs", len(payload))
	}
}

func wantClose(t *testing.T, c *websocket.Conn, code websocket.StatusCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, _, err := c.Read(ctx)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != code {
			t.Fatalf("tunnel ended with %d (%v), want %d", got, err, code)
		}
		return
	}
}

// quietGoroutines waits for the goroutine count to stop falling and returns it.
func quietGoroutines() int {
	n := runtime.NumGoroutine()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
		m := runtime.NumGoroutine()
		if m >= n {
			return n
		}
		n = m
	}
	return n
}

func TestCDPWrongKey403(t *testing.T) {
	a, id := cdpRig(t)
	for key, detail := range map[string]string{"": "API Key header is missing", "nope": "Invalid API Key"} {
		_, resp, err := a.dialCDP(id, key)
		if err == nil {
			t.Fatalf("key %q: upgraded", key)
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("key %q: response %+v, %v", key, resp, err)
		}
		body, _ := io.ReadAll(resp.Body)
		if d := detailOf(t, body); d != detail {
			t.Fatalf("key %q: detail %v, want %q", key, d, detail)
		}
	}
}

func TestCDPNoBrowser4404(t *testing.T) {
	a, running := cdpRig(t)
	stopped := a.createSession(api.StartSessionRequest{})
	startFakeBrowser(t, a.m, a.f, stopped)
	a.expect(http.StatusOK, "DELETE", "/session/"+stopped+"/browser/", nil)
	cdpEcho(t, a.openCDP(running), []byte("the running browser answers"))

	for name, id := range map[string]string{
		"unknown session": sessionid.Format("node-a", randomContainerID()),
		"another node":    sessionid.Format("node-b", randomContainerID()),
		"malformed":       "not-an-id",
		"no browser":      a.createSession(api.StartSessionRequest{}),
		"stopped browser": stopped,
	} {
		t.Run(name, func(t *testing.T) { wantClose(t, a.openCDP(id), 4404) })
	}
}

func TestCDPRelaysBinary(t *testing.T) {
	a, id := cdpRig(t)
	c := a.openCDP(id)
	cdpEcho(t, c, []byte(`{"id":1,"method":"Browser.getVersion"}`))
	big := make([]byte, 300<<10)
	for i := range big {
		big[i] = byte(i * 7)
	}
	cdpEcho(t, c, big)

	t.Run("client closes", func(t *testing.T) {
		if err := c.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Fatalf("close handshake: %v", err)
		}
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			a.m.mu.Lock()
			n := len(a.m.tunnels)
			a.m.mu.Unlock()
			if n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the tunnel is still tracked after the client closed")
			}
		}
	})

	t.Run("browser closes", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err == nil {
				_, _ = io.WriteString(conn, "bye")
				conn.Close()
			}
		}()
		pointCDPAt(t, ln.Addr().(*net.TCPAddr).Port)
		c := a.openCDP(id)
		typ, msg, err := c.Read(testCtx(t))
		if err != nil || typ != websocket.MessageBinary || string(msg) != "bye" {
			t.Fatalf("first message %v %q, %v", typ, msg, err)
		}
		wantClose(t, c, websocket.StatusNormalClosure)
	})
}

func TestCDPTextFrame1003(t *testing.T) {
	a, id := cdpRig(t)
	c := a.openCDP(id)
	if err := c.Write(testCtx(t), websocket.MessageText, []byte(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	wantClose(t, c, websocket.StatusUnsupportedData)
}

func TestStopBrowserEndsCDPTunnels(t *testing.T) {
	a, id := cdpRig(t)

	c := a.openCDP(id)
	cdpEcho(t, c, []byte("x"))
	a.m.closeTunnels(id)
	wantClose(t, c, websocket.StatusNormalClosure)
	if a.m.current(browserKey(id)) == nil {
		t.Fatal("closing the tunnels dropped the browser's link")
	}

	c = a.openCDP(id)
	cdpEcho(t, c, []byte("y"))
	a.expect(http.StatusOK, "DELETE", "/session/"+id+"/browser/", nil)
	wantClose(t, c, websocket.StatusNormalClosure)

	tunnel, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.m.trackTunnel(id, cancel)
	if _, err := a.m.StopBrowser(testCtx(t), id, false); err != nil || tunnel.Err() == nil {
		t.Fatalf("StopBrowser with no browser left its tunnel open (err %v)", err)
	}
}

func TestCloseSessionEndsCDPTunnels(t *testing.T) {
	a, warm := cdpRig(t)
	a.expect(http.StatusNoContent, "DELETE", "/session/"+warm+"/?force=true", nil)
	base := quietGoroutines()

	id := a.createSession(api.StartSessionRequest{})
	startFakeBrowser(t, a.m, a.f, id)
	c := a.openCDP(id)
	cdpEcho(t, c, []byte("before the close"))
	a.expect(http.StatusNoContent, "DELETE", "/session/"+id+"/?force=true", nil)
	deadline := time.Now().Add(2 * time.Second)
	wantClose(t, c, websocket.StatusNormalClosure)
	c.CloseNow()
	for n := runtime.NumGoroutine(); n > base; n = runtime.NumGoroutine() {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines 2 s after the close, %d before the tunnel:\n%s", n, base, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Run("each close step", func(t *testing.T) {
		for name, op := range map[string]func(context.Context, string) error{"Stop": a.m.Stop, "Remove": a.m.Remove} {
			id := a.createSession(api.StartSessionRequest{})
			tunnel, cancel := context.WithCancel(context.Background())
			a.m.trackTunnel(id, cancel)
			if err := op(testCtx(t), id); err != nil || tunnel.Err() == nil {
				t.Errorf("%s left the tunnel open (err %v)", name, err)
			}
			cancel()
		}
	})
}

func TestTunnelCountsAsActivity(t *testing.T) {
	a, id := cdpRig(t)
	clock := &testClock{t: time.Unix(1_700_000_000, 0)}
	a.m.now = clock.Now
	c := a.openCDP(id)
	cdpEcho(t, c, []byte("open"))
	if !a.m.hasTunnels(id) {
		t.Fatal("no tunnel is tracked while the CDP connection is open")
	}
	closed := clock.Advance(time.Hour)
	if err := c.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close handshake: %v", err)
	}
	for deadline := time.Now().Add(2 * time.Second); a.m.hasTunnels(id); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the tunnel is still tracked after the client closed")
		}
	}
	wantSeen(t, a.m, id, closed)
}

func TestRemoveLeavesNoTunnelActivity(t *testing.T) {
	a, id := cdpRig(t)
	c := a.openCDP(id)
	cdpEcho(t, c, []byte("open"))
	a.expect(http.StatusNoContent, "DELETE", "/session/"+id+"/?force=true", nil)
	wantClose(t, c, websocket.StatusNormalClosure)
	c.CloseNow()
	for deadline := time.Now().Add(2 * time.Second); a.m.hasTunnels(id); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the tunnel is still tracked after the remove")
		}
	}
	time.Sleep(100 * time.Millisecond)
	if _, ok := a.m.lastSeen(id); ok {
		t.Fatal("a tunnel closed by Remove brought the activity entry back")
	}
}
