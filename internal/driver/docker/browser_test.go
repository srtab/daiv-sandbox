//go:build docker

package docker

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

func newBrowserSpec() driver.BrowserSpec {
	return driver.BrowserSpec{
		Image:       "alpine:latest",
		Node:        testNode,
		Runtime:     testRuntime,
		SessionID:   "sess-" + randomHex(6),
		PidsLimit:   512,
		MemoryBytes: 256 << 20,
		NanoCPUs:    1_000_000_000,
		AgentVolume: agentVolume,
		InitFiles: []driver.InitFile{
			{Path: "/home/browser", Dir: true, Mode: 0o755, UID: 1000, GID: 1000},
			{Path: "/run/daiv-agent", Dir: true, Mode: 0o700, UID: 1000, GID: 1000},
		},
	}
}

func createBrowser(t *testing.T, s driver.BrowserSpec) string {
	t.Helper()
	id, err := testDriver.CreateBrowser(testCtx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testDriver.RemoveBrowser(testCtx(t), id); err != nil && !errors.Is(err, driver.ErrNotFound) {
			t.Errorf("cleanup %s: %v", id, err)
		}
	})
	return id
}

func startBrowser(t *testing.T, s driver.BrowserSpec) string {
	t.Helper()
	id := createBrowser(t, s)
	if err := testDriver.StartBrowser(testCtx(t), id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestCreateBrowser(t *testing.T) {
	s := newBrowserSpec()
	id := createBrowser(t, s)
	ins, err := testDriver.c.ContainerInspect(testCtx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	hc, cfg := ins.HostConfig, ins.Config
	wantLabels := map[string]string{labelNode: testNode, labelKind: "browser", labelOwner: s.SessionID}
	for k, v := range wantLabels {
		if cfg.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, cfg.Labels[k], v)
		}
	}
	if cfg.User != "1000:1000" {
		t.Errorf("User %q", cfg.User)
	}
	if !slices.Equal(cfg.Entrypoint, []string{"/opt/daiv-agent/daiv-agent", "init", "--browser"}) || len(cfg.Cmd) != 0 {
		t.Errorf("Entrypoint %v Cmd %v", cfg.Entrypoint, cfg.Cmd)
	}
	if hc.NetworkMode != "none" || hc.Runtime != testRuntime {
		t.Errorf("NetworkMode %q Runtime %q", hc.NetworkMode, hc.Runtime)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Equal(hc.SecurityOpt, []string{"no-new-privileges"}) {
		t.Errorf("CapDrop %v SecurityOpt %v", hc.CapDrop, hc.SecurityOpt)
	}
	if hc.Init != nil && *hc.Init {
		t.Error("docker --init is on")
	}
	if hc.Memory != s.MemoryBytes || hc.MemorySwap != s.MemoryBytes || hc.NanoCPUs != s.NanoCPUs {
		t.Errorf("Memory %d MemorySwap %d NanoCPUs %d", hc.Memory, hc.MemorySwap, hc.NanoCPUs)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != s.PidsLimit {
		t.Errorf("PidsLimit %v", hc.PidsLimit)
	}
	if len(hc.Ulimits) != 0 {
		t.Errorf("Ulimits %v", hc.Ulimits)
	}
	var found bool
	for _, m := range ins.Mounts {
		if m.Destination == "/opt/daiv-agent" {
			found = true
			if m.Type != mount.TypeVolume || m.Name != agentVolume || m.RW {
				t.Errorf("agent mount %+v", m)
			}
		}
	}
	if !found {
		t.Errorf("no agent mount: %+v", ins.Mounts)
	}
	if _, ok := cfg.Labels[labelWorkspace]; ok {
		t.Errorf("browser carries a workspace label: %v", cfg.Labels)
	}
}

func TestFindBrowserBySession(t *testing.T) {
	ctx := testCtx(t)
	s := newBrowserSpec()
	if _, err := testDriver.FindBrowser(ctx, testNode, s.SessionID); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("FindBrowser before create: %v", err)
	}
	id := createBrowser(t, s)
	st, err := testDriver.FindBrowser(ctx, testNode, s.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	want := driver.BrowserState{ID: id, MemoryBytes: s.MemoryBytes, NanoCPUs: s.NanoCPUs}
	if st != want {
		t.Errorf("FindBrowser = %+v, want %+v", st, want)
	}
	if _, err := testDriver.FindBrowser(ctx, "other-"+testNode, s.SessionID); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("other node: %v", err)
	}
	if _, err := testDriver.FindBrowser(ctx, testNode, "other-"+s.SessionID); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("other session: %v", err)
	}
	sb := create(t, newSpec())
	if st, err := testDriver.Inspect(ctx, sb); err != nil || st.ID != sb {
		t.Fatalf("sandbox Inspect: %+v %v", st, err)
	}
	if _, err := testDriver.FindBrowser(ctx, testNode, sb); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("sandbox found as browser: %v", err)
	}
	if err := testDriver.StartBrowser(ctx, id); err != nil {
		t.Fatal(err)
	}
	if st, err := testDriver.FindBrowser(ctx, testNode, s.SessionID); err != nil || !st.Running {
		t.Errorf("after start: %+v %v", st, err)
	}
}

func TestUpdateBrowserLimits(t *testing.T) {
	ctx := testCtx(t)
	s := newBrowserSpec()
	id := startBrowser(t, s)
	if err := testDriver.UpdateBrowser(ctx, id, 512<<20, 2_000_000_000, 1024); err != nil {
		t.Fatal(err)
	}
	ins, err := testDriver.c.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	hc := ins.HostConfig
	if hc.Memory != 512<<20 || hc.MemorySwap != 512<<20 || hc.NanoCPUs != 2_000_000_000 ||
		hc.PidsLimit == nil || *hc.PidsLimit != 1024 {
		t.Errorf("Memory %d MemorySwap %d NanoCPUs %d PidsLimit %v", hc.Memory, hc.MemorySwap, hc.NanoCPUs, hc.PidsLimit)
	}
	st, err := testDriver.FindBrowser(ctx, testNode, s.SessionID)
	if err != nil || st.MemoryBytes != 512<<20 || st.NanoCPUs != 2_000_000_000 {
		t.Errorf("FindBrowser = %+v, %v", st, err)
	}
	if err := testDriver.UpdateBrowser(ctx, id, 128<<20, 500_000_000, 576); err != nil {
		t.Errorf("lowering limits: %v", err)
	}
}

func TestExecAsSeparatesStreams(t *testing.T) {
	id := startBrowser(t, newBrowserSpec())
	code, stdout, stderr, err := testDriver.ExecAs(testCtx(t), id, "1000:1000",
		[]string{"sh", "-c", "echo out; echo err >&2; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	if code != 3 || string(stdout) != "out\n" || string(stderr) != "err\n" {
		t.Errorf("code %d stdout %q stderr %q", code, stdout, stderr)
	}
	_, stdout, _, err = testDriver.ExecAs(testCtx(t), id, "1000:1000", []string{"id", "-u"})
	if err != nil || string(stdout) != "1000\n" {
		t.Errorf("id -u: %q %v", stdout, err)
	}
}

func TestCopyFilesAndPathExists(t *testing.T) {
	ctx := testCtx(t)
	files := []driver.InitFile{
		{Path: "/home/browser/.daiv", Dir: true, Mode: 0o755, UID: 1000, GID: 1000},
		{Path: "/home/browser/.daiv/egress-ca.crt", Mode: 0o644, UID: 1000, GID: 1000, Content: []byte("pem\n")},
	}
	for name, id := range map[string]string{
		"browser": startBrowser(t, newBrowserSpec()),
		"sandbox": start(t, newSpec()),
	} {
		t.Run(name, func(t *testing.T) {
			if ok, err := testDriver.PathExists(ctx, id, "/home/browser/.daiv/egress-ca.crt"); err != nil || ok {
				t.Fatalf("before copy: %v %v", ok, err)
			}
			if err := testDriver.CopyFiles(ctx, id, files); err != nil {
				t.Fatal(err)
			}
			if ok, err := testDriver.PathExists(ctx, id, "/home/browser/.daiv/egress-ca.crt"); err != nil || !ok {
				t.Errorf("after copy: %v %v", ok, err)
			}
			if ok, err := testDriver.PathExists(ctx, id, "/home/browser/.daiv"); err != nil || !ok {
				t.Errorf("directory: %v %v", ok, err)
			}
			if got := statOwner(t, id, name == "browser"); got != "1000:1000 644\n" {
				t.Errorf("stat %q", got)
			}
		})
	}
	if _, err := testDriver.PathExists(ctx, "no-such-container", "/x"); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("missing container: %v", err)
	}
	if err := testDriver.CopyFiles(ctx, "no-such-container", files); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("missing container: %v", err)
	}
}

func statOwner(t *testing.T, id string, browser bool) string {
	t.Helper()
	argv := []string{"stat", "-c", "%u:%g %a", "/home/browser/.daiv/egress-ca.crt"}
	if browser {
		_, out, _, err := testDriver.ExecAs(testCtx(t), id, "0", argv)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	return execRoot(t, id, argv...)
}

func TestSandboxCallsRefuseBrowser(t *testing.T) {
	ctx := testCtx(t)
	id := startBrowser(t, newBrowserSpec())
	calls := map[string]error{
		"Start":    testDriver.Start(ctx, id),
		"Stop":     testDriver.Stop(ctx, id, time.Second),
		"Pause":    testDriver.Pause(ctx, id),
		"Unpause":  testDriver.Unpause(ctx, id),
		"Remove":   testDriver.Remove(ctx, id, true),
		"Inspect":  func() error { _, err := testDriver.Inspect(ctx, id); return err }(),
		"ExecRoot": func() error { _, _, err := testDriver.ExecRoot(ctx, id, []string{"true"}, nil); return err }(),
	}
	for name, err := range calls {
		if !errors.Is(err, driver.ErrNotFound) {
			t.Errorf("%s on a browser: %v", name, err)
		}
	}
	list, err := testDriver.List(ctx, testNode)
	if err != nil || slices.ContainsFunc(list, func(s driver.State) bool { return s.ID == id }) {
		t.Errorf("List includes the browser: %+v %v", list, err)
	}
}

func TestBrowserCallsRefuseSandbox(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	calls := map[string]error{
		"StartBrowser":  testDriver.StartBrowser(ctx, id),
		"StopBrowser":   testDriver.StopBrowser(ctx, id, time.Second),
		"RemoveBrowser": testDriver.RemoveBrowser(ctx, id),
		"UpdateBrowser": testDriver.UpdateBrowser(ctx, id, 64<<20, 0, 0),
		"ExecAs":        func() error { _, _, _, err := testDriver.ExecAs(ctx, id, "0", []string{"true"}); return err }(),
	}
	for name, err := range calls {
		if !errors.Is(err, driver.ErrNotFound) {
			t.Errorf("%s on a sandbox: %v", name, err)
		}
	}
}

func TestStopBrowser(t *testing.T) {
	ctx := testCtx(t)
	s := newBrowserSpec()
	id := startBrowser(t, s)
	if err := testDriver.StopBrowser(ctx, id, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if st, err := testDriver.FindBrowser(ctx, testNode, s.SessionID); err != nil || st.Running {
		t.Errorf("after stop: %+v %v", st, err)
	}
	if err := testDriver.RemoveBrowser(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := testDriver.RemoveBrowser(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("second remove: %v", err)
	}
}

func TestImagePresentAndPull(t *testing.T) {
	ctx := testCtx(t)
	if ok, err := testDriver.ImagePresent(ctx, "alpine:latest"); err != nil || !ok {
		t.Errorf("alpine: %v %v", ok, err)
	}
	if ok, err := testDriver.ImagePresent(ctx, "daiv-sandbox-no-such-image:0"); err != nil || ok {
		t.Errorf("missing image: %v %v", ok, err)
	}
	if err := testDriver.PullImage(ctx, "alpine:latest"); err != nil {
		t.Errorf("pull present image: %v", err)
	}
}

func TestCreateBrowserMissingImageIsImageUnavailable(t *testing.T) {
	s := newBrowserSpec()
	s.Image = "127.0.0.1:1/daiv-sandbox/no-such-image:0"
	_, err := testDriver.CreateBrowser(testCtx(t), s)
	if !errors.Is(err, driver.ErrImageUnavailable) {
		t.Errorf("err %v", err)
	}
}

func TestKindCheckRefusesForeignContainer(t *testing.T) {
	ctx := testCtx(t)
	if err := testDriver.ensureImage(ctx, "alpine:latest"); err != nil {
		t.Fatal(err)
	}
	resp, err := testDriver.c.ContainerCreate(ctx, &container.Config{Image: "alpine:latest"}, nil, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testDriver.forceRemove(testCtx(t), resp.ID) })

	if _, err := testDriver.Attach(ctx, resp.ID); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("Attach: %v", err)
	}
	if err := testDriver.CopyFiles(ctx, resp.ID, []driver.InitFile{{Path: "/x", Mode: 0o644}}); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("CopyFiles: %v", err)
	}
	if ok, err := testDriver.PathExists(ctx, resp.ID, "/"); !errors.Is(err, driver.ErrNotFound) || ok {
		t.Errorf("PathExists: %v %v", ok, err)
	}
}
