package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
)

const testEngineImage = "docker:test-dind"

func withEngine(cfg Config) Config {
	cfg.EngineRuntime, cfg.EngineImage = "runsc-docker", testEngineImage
	cfg.EngineMemoryBytes, cfg.EngineCpus, cfg.EnginePidsLimit = 4<<30, 2, 2048
	return cfg
}

// dockerPing asks the Docker socket inside the session's sandbox, as its Docker CLI would.
func dockerPing(t *testing.T, f *fakeDriver, cid string) (string, error) {
	t.Helper()
	sock := filepath.Join(f.container(cid).run, "docker.sock")
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}
	req, err := http.NewRequestWithContext(testCtx(t), http.MethodGet, "http://docker/_ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func wantPing(t *testing.T, f *fakeDriver, cid, id string) {
	t.Helper()
	if got, err := dockerPing(t, f, cid); err != nil || got != id {
		t.Fatalf("docker ping in the sandbox = %q, %v; want its own engine %q", got, err, id)
	}
}

func TestDockerSessionReachesItsOwnEngine(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	one := a.createSession(api.StartSessionRequest{Docker: true, Environment: map[string]string{"A": "1"}})
	two := a.createSession(api.StartSessionRequest{Docker: true})
	wantPing(t, a.f, a.cid(one), one)
	wantPing(t, a.f, a.cid(two), two)

	e := a.f.engineOf(one).engine
	sandbox := a.f.container(a.cid(one))
	if e.Runtime != "runsc-docker" || e.Image != testEngineImage || e.Workspace != sandbox.workspace || e.MemoryBytes != 4<<30 ||
		e.NanoCPUs != 2e9 || e.PidsLimit != 2048 || e.AgentVolume != a.m.cfg.AgentVolume {
		t.Errorf("engine spec %+v", e)
	}
	env := sandbox.spec.Env
	if env["DOCKER_HOST"] != "unix:///run/daiv-agent/docker.sock" || env["A"] != "1" ||
		env["TESTCONTAINERS_HOST_OVERRIDE"] != "localhost" {
		t.Errorf("sandbox environment %v", env)
	}
	if _, ok := sandbox.files["/home/daiv-sandbox/.docker/config.json"]; ok || len(e.Env) != 0 {
		t.Errorf("a session without egress got proxy settings: engine %v", e.Env)
	}
}

func TestSessionWithoutDockerGetsNoEngine(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{})
	a.expect(204, "GET", "/session/"+id+"/", nil)
	a.expect(204, "DELETE", "/session/"+id+"/?force=true", nil)
	if got := a.f.journal(); slices.ContainsFunc(got, func(op string) bool { return strings.HasSuffix(op, "Engine") }) {
		t.Fatalf("engine operations %v", got)
	}
}

func TestDockerNeedsAnEngineRuntime(t *testing.T) {
	a := newAPI(t, testConfig())
	raw := a.expect(400, "POST", "/session/", api.StartSessionRequest{BaseImage: "alpine:latest", Docker: true})
	if d := detailOf(t, raw); d != ErrDockerUnavailable.Error() {
		t.Fatalf("detail %q", d)
	}
	if len(a.f.created) != 0 {
		t.Fatal("a refused session left a sandbox")
	}
	if got := string(a.expect(200, "GET", "/-/capabilities/", nil)); !strings.Contains(got, `"docker":false`) {
		t.Fatalf("capabilities %s", got)
	}
	b := newAPI(t, withEngine(testConfig()))
	if got := string(b.expect(200, "GET", "/-/capabilities/", nil)); !strings.Contains(got, `"docker":true`) {
		t.Fatalf("capabilities %s", got)
	}
}

func TestFailedEngineLeavesNoSandbox(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	a.f.set(func(f *fakeDriver) { f.pullErr = errors.New("registry down") })
	a.expect(503, "POST", "/session/", api.StartSessionRequest{BaseImage: "alpine:latest", Docker: true})
	if a.f.container(a.f.created[0]) != nil || len(a.f.volumes) != 0 {
		t.Fatal("the failed session left its sandbox or workspace")
	}
}

func TestEngineFollowsTheSession(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{Docker: true})
	engine := a.f.engineOf(id).id

	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if a.f.engineOf(id).running {
		t.Fatal("closing the session left the engine running")
	}
	a.expect(204, "GET", "/session/"+id+"/", nil)
	if e := a.f.engineOf(id); e == nil || e.id != engine {
		t.Fatal("the session came back with another engine")
	}
	wantPing(t, a.f, a.cid(id), id)

	n := len(a.f.journal())
	a.expect(204, "DELETE", "/session/"+id+"/?force=true", nil)
	if got := a.f.journal()[n:]; !slices.Equal(got, []string{"RemoveEngine", "Remove"}) {
		t.Fatalf("removal ran %v; the engine must go first, as it holds the workspace volume", got)
	}
}

func TestCrashedEngineIsRestartedOnTheNextRequest(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{Docker: true})
	if err := a.f.StopEngine(testCtx(t), a.f.engineOf(id).id, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerPing(t, a.f, a.cid(id)); err == nil {
		t.Fatal("a stopped engine answered")
	}
	a.expect(204, "GET", "/session/"+id+"/", nil)
	wantPing(t, a.f, a.cid(id), id)
}

func TestStoppedEngineWithoutASharedWorkspaceIsReplaced(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{Docker: true})
	old := a.f.engineOf(id)
	a.f.set(func(*fakeDriver) { old.old = true })
	a.expect(204, "GET", "/session/"+id+"/", nil)
	if e := a.f.engineOf(id); e != old {
		t.Fatal("a running engine was replaced")
	}

	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	a.f.set(func(f *fakeDriver) { f.pullErr = errors.New("registry down"); delete(f.images, testEngineImage) })
	a.expect(204, "GET", "/session/"+id+"/", nil)
	if e := a.f.engineOf(id); e != old || e.running {
		t.Fatal("the old engine was started, or removed with no image for a new one")
	}

	a.f.set(func(f *fakeDriver) { f.pullErr = nil; f.images[testEngineImage] = true })
	a.expect(204, "GET", "/session/"+id+"/", nil)
	if e := a.f.engineOf(id); e == nil || e == old {
		t.Fatal("the old engine was not replaced")
	}
	wantPing(t, a.f, a.cid(id), id)
}

func TestSessionWorksWithoutItsEngine(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{Docker: true})
	if err := a.f.RemoveEngine(testCtx(t), a.f.engineOf(id).id); err != nil {
		t.Fatal(err)
	}
	a.f.set(func(f *fakeDriver) { f.pullErr, f.images = errors.New("registry down"), map[string]bool{} })
	if got := a.run(id, api.RunRequest{Commands: []string{"echo ok"}}); got[0].Output != "ok\n" {
		t.Fatalf("run = %+v", got)
	}
}

func TestCloseFailsWhileTheEngineRuns(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{Docker: true})
	a.f.set(func(f *fakeDriver) { f.stopEngineErr = unavailable(errors.New("timed out")) })
	a.expect(503, "DELETE", "/session/"+id+"/", nil)
	if !a.f.container(a.cid(id)).running {
		t.Fatal("the sandbox stopped, so nothing would stop its engine")
	}
	a.f.set(func(f *fakeDriver) { f.stopEngineErr = nil })
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if a.f.engineOf(id).running || a.f.container(a.cid(id)).running {
		t.Fatal("the retry left something running")
	}
}

func TestSessionDoesNotWaitForTheEngineImage(t *testing.T) {
	a := newAPI(t, withEngine(testConfig()))
	id := a.createSession(api.StartSessionRequest{Docker: true})
	if err := a.f.RemoveEngine(testCtx(t), a.f.engineOf(id).id); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	a.f.set(func(f *fakeDriver) { f.pullGate = gate; delete(f.images, testEngineImage) })
	for range 2 {
		a.expect(204, "GET", "/session/"+id+"/", nil)
	}
	if a.f.engineOf(id) != nil {
		t.Fatal("an engine without its image")
	}
	close(gate)
	waitFor(t, 10*time.Second, func() bool {
		a.expect(204, "GET", "/session/"+id+"/", nil)
		return a.f.engineOf(id) != nil
	})
	wantPing(t, a.f, a.cid(id), id)
}

func TestReaperRemovesOrphanEngines(t *testing.T) {
	m, f := newTestManager(t, withEngine(testConfig()))
	ctx := testCtx(t)
	id, _ := create(t, m, api.StartSessionRequest{Docker: true})
	orphan := sessionid.Format("node-a", randomContainerID())
	if _, err := f.CreateEngine(ctx, driver.EngineSpec{Image: testEngineImage, Node: "node-a", SessionID: orphan}); err != nil {
		t.Fatal(err)
	}
	if r := m.Reap(ctx); r.Engines != 1 {
		t.Fatalf("reaped %+v", r)
	}
	if f.engineOf(orphan) != nil || f.engineOf(id) == nil {
		t.Fatal("the reaper kept the orphan or removed a live session's engine")
	}
}

func TestCheckEngineRuntime(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		args    []string
		ok      bool
	}{
		"gvisor":         {"/usr/bin/runsc", []string{"--overlay2=none", "--net-raw"}, true},
		"gvisor =true":   {"/usr/bin/runsc", []string{"--net-raw=true"}, true},
		"no raw sockets": {"/usr/bin/runsc", nil, false},
		"raw sockets off": {
			"/usr/bin/runsc", []string{"--net-raw=false"}, false,
		},
		"runc":           {"runc", []string{"--net-raw"}, false},
		"not registered": {"", nil, false},
	} {
		if err := CheckEngineRuntime("r", tc.command, tc.args); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEngineRuntimeWarning(t *testing.T) {
	if w := EngineRuntimeWarning("r", []string{"--net-raw", "--file-access-mounts=exclusive"}); w != "" {
		t.Errorf("warned about a fast runtime: %s", w)
	}
	for _, args := range [][]string{nil, {"--net-raw"}, {"--file-access-mounts=shared"}} {
		if EngineRuntimeWarning("r", args) == "" {
			t.Errorf("%v: no warning", args)
		}
	}
}

func TestDockerWithEgressUsesTheProxy(t *testing.T) {
	r := newEgressRig(t, "127.0.0.1:1")
	r.m.cfg = withEngine(r.m.cfg)
	id, cid := create(t, r.m, api.StartSessionRequest{Docker: true, Egress: &api.EgressConfigRequest{
		Policy: api.EgressPolicy{Default: "allow", Intercept: "all"},
	}})
	e := r.f.engineOf(id)
	if e.engine.Env["HTTPS_PROXY"] != "http://127.0.0.1:3128" {
		t.Errorf("engine environment %v", e.engine.Env)
	}
	if ca, ok := e.files[engineCAPath]; !ok || !strings.Contains(string(ca.Content), "BEGIN CERTIFICATE") {
		t.Error("the engine does not trust the egress CA")
	}
	for _, name := range []string{agent.CABundleFile, agent.CACertFile, agent.JavaStoreFile, agent.AptConfFile, agent.WgetConfFile} {
		if f, ok := e.files[agent.EngineCADir+"/"+name]; !ok || len(f.Content) == 0 || f.Mode != 0o644 {
			t.Errorf("the engine has no %s for its containers", name)
		}
	}
	ca := e.files[engineCAPath].Content
	if bundle := e.files[agent.EngineCADir+"/"+agent.CABundleFile].Content; !bytes.HasSuffix(bundle, ca) || len(bundle) == len(ca) {
		t.Error("the containers' bundle must hold the public roots and the egress CA")
	}
	conf, ok := r.f.fileOf(cid, "/home/daiv-sandbox/.docker/config.json")
	if !ok || !strings.Contains(string(conf.Content), `"httpsProxy":"http://172.17.0.1:3128"`) {
		t.Errorf("Docker client config %s", conf.Content)
	}
	if got := r.f.container(cid).spec.Env["DOCKER_CONFIG"]; got != "/home/daiv-sandbox/.docker" {
		t.Errorf("DOCKER_CONFIG %q", got)
	}
}
