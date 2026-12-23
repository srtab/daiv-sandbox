//go:build docker

package docker

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"
	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

var (
	testDriver  *Driver
	testNode    = "test-" + randomHex(6)
	testRuntime = "runsc"
	agentBin    []byte
	agentVolume string
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	if r := os.Getenv("TEST_RUNTIME"); r != "" {
		testRuntime = r
	}
	var err error
	if agentBin, err = buildAgent(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if testDriver, err = New(Options{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer testDriver.Close()
	defer sweep()
	defer sweepDialers()

	version := "test-" + randomHex(8)
	defer removeVolume(agentVolumePrefix + version)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if agentVolume, err = testDriver.EnsureAgent(ctx, version, map[string][]byte{"daiv-agent": agentBin}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func buildAgent() ([]byte, error) {
	dir, err := os.MkdirTemp("", "daiv-agent-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "daiv-agent")
	cmd := exec.Command("go", "build", "-o", out, "github.com/srtab/daiv-sandbox/cmd/daiv-agent")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build daiv-agent: %v\n%s", err, b)
	}
	return os.ReadFile(out)
}

func sweep() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sweepEngines(ctx)
	states, _ := testDriver.List(ctx, testNode)
	for _, st := range states {
		_ = testDriver.Remove(ctx, st.ID, true)
	}
	bs, _ := testDriver.c.ContainerList(ctx, container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", labelKind+"="+kindBrowser), filters.Arg("label", labelNode+"="+testNode)),
	})
	for _, b := range bs {
		_ = testDriver.RemoveBrowser(ctx, b.ID)
	}
	vols, _ := testDriver.c.VolumeList(ctx, volume.ListOptions{Filters: filters.NewArgs(filters.Arg("label", labelNode+"="+testNode))})
	for _, v := range vols.Volumes {
		removeVolume(v.Name)
	}
}

func removeVolume(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = testDriver.c.VolumeRemove(ctx, name, true)
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func newSpec() driver.SandboxSpec {
	return driver.SandboxSpec{
		Image:       "alpine:latest",
		Node:        testNode,
		Runtime:     testRuntime,
		User:        "1000:1000",
		PidsLimit:   512,
		AgentVolume: agentVolume,
		InitFiles: []driver.InitFile{
			{Path: "/workspace", Dir: true, Mode: 0o755, UID: 1000, GID: 1000},
			{Path: "/run/daiv-agent", Dir: true, Mode: 0o700, UID: 1000, GID: 1000},
		},
	}
}

func copyDeliverySpec() driver.SandboxSpec {
	s := newSpec()
	s.AgentVolume = ""
	s.InitFiles = append(s.InitFiles, driver.InitFile{Path: driver.AgentPath, Mode: 0o555, Content: agentBin})
	return s
}

func create(t *testing.T, s driver.SandboxSpec) string {
	t.Helper()
	id, err := testDriver.Create(testCtx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := testDriver.Remove(ctx, id, true); err != nil && !errors.Is(err, driver.ErrNotFound) {
			t.Errorf("cleanup %s: %v", id, err)
		}
	})
	return id
}

func start(t *testing.T, s driver.SandboxSpec) string {
	t.Helper()
	id := create(t, s)
	if err := testDriver.Start(testCtx(t), id); err != nil {
		t.Fatal(err)
	}
	return id
}

// attach retries until the agent has created its socket, which races a fresh Start.
func attach(t *testing.T, id string) *yamux.Session {
	t.Helper()
	var last error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		s, err := tryAttach(id)
		if err == nil {
			t.Cleanup(func() { s.Close() })
			return s
		}
		t.Logf("attach retry: %v", err)
		last = err
	}
	t.Fatalf("agent never answered: %v", last)
	return nil
}

func tryAttach(id string) (*yamux.Session, error) {
	actx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	rwc, err := testDriver.Attach(actx, id)
	cancel()
	if err != nil {
		return nil, err
	}
	s, err := wire.ClientSession(rwc)
	if err != nil {
		rwc.Close()
		return nil, err
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ccancel()
	if err := wire.Call(cctx, s, wire.OpPing, struct{}{}, nil); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func execRoot(t *testing.T, id string, argv ...string) string {
	t.Helper()
	code, out, err := testDriver.ExecRoot(testCtx(t), id, argv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("%v: exit %d: %s", argv, code, out)
	}
	return string(out)
}

func runAsAgent(t *testing.T, s *yamux.Session, command string) (int, string) {
	t.Helper()
	ctx := testCtx(t)
	var started api.ExecStartResponse
	err := wire.Call(ctx, s, wire.OpExecStart,
		wire.ExecStartArgs{Command: command, Workdir: "/workspace", TimeoutSeconds: 30}, &started)
	if err != nil {
		t.Fatal(err)
	}
	var st api.ExecStatus
	out, err := wire.CallReadBody(ctx, s, wire.OpExecGet,
		wire.ExecGetArgs{ExecID: started.ExecID, WaitSeconds: 30}, &st, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if st.ExitCode == nil {
		t.Fatalf("%q did not finish: %+v", command, st)
	}
	return *st.ExitCode, string(out)
}

func statusFields(out string) map[string]string {
	fields := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if ok {
			fields[k] = strings.TrimSpace(v)
		}
	}
	return fields
}

func TestSandboxSettings(t *testing.T) {
	ctx := testCtx(t)
	s := newSpec()
	s.MemoryBytes = 256 << 20
	s.NanoCPUs = 1_000_000_000
	s.Env = map[string]string{"TEST_VAR": "x"}
	id := start(t, s)

	pid1 := statusFields(execRoot(t, id, "cat", "/proc/1/status"))
	if pid1["CapEff"] != "0000000000000000" || pid1["CapBnd"] != "0000000000000000" || pid1["NoNewPrivs"] != "1" {
		t.Errorf("PID 1 CapEff=%q CapBnd=%q NoNewPrivs=%q", pid1["CapEff"], pid1["CapBnd"], pid1["NoNewPrivs"])
	}
	if uid := strings.Fields(pid1["Uid"]); len(uid) == 0 || uid[0] != "1000" {
		t.Errorf("PID 1 Uid=%q", pid1["Uid"])
	}
	if self := statusFields(execRoot(t, id, "cat", "/proc/self/status")); self["CapEff"] != "0000000000000000" {
		t.Errorf("root exec CapEff=%q", self["CapEff"])
	}

	var ifaces []string
	for i, line := range strings.Split(strings.TrimSpace(execRoot(t, id, "cat", "/proc/net/dev")), "\n") {
		if i >= 2 {
			name, _, _ := strings.Cut(strings.TrimSpace(line), ":")
			ifaces = append(ifaces, name)
		}
	}
	if !slices.Equal(ifaces, []string{"lo"}) {
		t.Errorf("interfaces %v, want [lo]", ifaces)
	}

	ins, err := testDriver.c.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	hc, cfg := ins.HostConfig, ins.Config
	wantPids, wantUlimits := int64(512), []string(nil)
	if testRuntime == "runsc" {
		wantPids, wantUlimits = 512*runscHostPidsPerProcess+runscHostPidsBase, []string{"nproc=512:512"}
	}
	var ulimits []string
	for _, u := range hc.Ulimits {
		ulimits = append(ulimits, fmt.Sprintf("%s=%d:%d", u.Name, u.Soft, u.Hard))
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != wantPids || !slices.Equal(ulimits, wantUlimits) {
		t.Errorf("PidsLimit %v Ulimits %v", hc.PidsLimit, ulimits)
	}
	if hc.NetworkMode != "none" || cfg.User != "1000:1000" || hc.Runtime != testRuntime {
		t.Errorf("NetworkMode %q User %q Runtime %q", hc.NetworkMode, cfg.User, hc.Runtime)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Equal(hc.SecurityOpt, []string{"no-new-privileges"}) {
		t.Errorf("CapDrop %v SecurityOpt %v", hc.CapDrop, hc.SecurityOpt)
	}
	if hc.Init != nil && *hc.Init {
		t.Error("docker --init is on")
	}
	if hc.Memory != s.MemoryBytes || hc.NanoCPUs != s.NanoCPUs {
		t.Errorf("Memory %d NanoCPUs %d", hc.Memory, hc.NanoCPUs)
	}
	if !slices.Equal(cfg.Entrypoint, []string{"/opt/daiv/daiv-agent", "init"}) || len(cfg.Cmd) != 0 {
		t.Errorf("Entrypoint %v Cmd %v", cfg.Entrypoint, cfg.Cmd)
	}
	if !slices.Contains(cfg.Env, "TEST_VAR=x") {
		t.Errorf("Env %v", cfg.Env)
	}
	ws := cfg.Labels[labelWorkspace]
	if cfg.Labels[labelNode] != testNode || cfg.Labels[labelKind] != "sandbox" || !strings.HasPrefix(ws, "daiv-sandbox-ws-") ||
		len(ws) != len("daiv-sandbox-ws-")+32 {
		t.Errorf("labels %v", cfg.Labels)
	}
	mounts := map[string]container.MountPoint{}
	for _, m := range ins.Mounts {
		mounts[m.Destination] = m
	}
	if m := mounts["/opt/daiv"]; m.Type != mount.TypeVolume || m.Name != agentVolume || m.RW {
		t.Errorf("/opt/daiv mount %+v", m)
	}
	if m := mounts["/workspace"]; m.Type != mount.TypeVolume || m.Name != ws || !m.RW {
		t.Errorf("/workspace mount %+v", m)
	}
	vol, err := testDriver.c.VolumeInspect(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	_, shared := workspaceMount(vol)
	if got := ins.HostConfig.Annotations; !maps.Equal(got, shared) || vol.Mountpoint == "" {
		t.Errorf("annotations %v do not mark %s as shared", got, vol.Mountpoint)
	}
	if vol.Labels[labelNode] != testNode || vol.Labels[labelKind] != "workspace" {
		t.Errorf("workspace volume labels %v", vol.Labels)
	}

	want := driver.State{ID: id, Node: testNode, Running: true, Workspace: ws}
	st, err := testDriver.Inspect(ctx, id)
	st.Created = time.Time{}
	if err != nil || st != want {
		t.Errorf("Inspect = %+v, %v; want %+v", st, err, want)
	}
	list, err := testDriver.List(ctx, testNode)
	for i := range list {
		list[i].Created = time.Time{}
	}
	if err != nil || !slices.Contains(list, want) {
		t.Errorf("List = %+v, %v; want it to contain %+v", list, err, want)
	}
	if list, err := testDriver.List(ctx, "other-"+testNode); err != nil || len(list) != 0 {
		t.Errorf("List(other node) = %+v, %v", list, err)
	}
}

func TestProcessCapSaturationKeepsSandbox(t *testing.T) {
	s := newSpec()
	s.PidsLimit = 128
	id := start(t, s)
	sess := attach(t, id)
	_, out := runAsAgent(t, sess, "while :; do sleep 3 & echo x; done")
	if n := strings.Count(out, "x\n"); n == 0 || n > int(s.PidsLimit) {
		t.Errorf("started %d processes under a cap of %d", n, s.PidsLimit)
	}
	if st, err := testDriver.Inspect(testCtx(t), id); err != nil || !st.Running {
		t.Fatalf("sandbox after saturating its process cap: %+v, %v", st, err)
	}
	if code, out := runAsAgent(t, sess, "echo alive"); code != 0 || out != "alive\n" {
		t.Errorf("after saturation: exit %d %q", code, out)
	}
}

func TestAgentSurvivesForkBomb(t *testing.T) {
	for round := range 4 {
		s := newSpec()
		s.Image = "python:3.14-slim-trixie" // bash retries a failed fork, so its bomb keeps the cap saturated
		id := start(t, s)
		sess := attach(t, id)
		runAsAgent(t, sess, ":(){ :|:& };:")
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = wire.Call(ctx, sess, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &api.FsLsResponse{})
					cancel()
				}
			})
		}
		wg.Wait()
		if st, err := testDriver.Inspect(testCtx(t), id); err != nil || !st.Running {
			t.Fatalf("round %d: the agent died under a fork bomb: %+v, %v", round, st, err)
		}
	}
}

func TestAttachPing(t *testing.T) {
	id := start(t, newSpec())
	s := attach(t, id)
	var res wire.PingResult
	if err := wire.Call(testCtx(t), s, wire.OpPing, struct{}{}, &res); err != nil {
		t.Fatal(err)
	}
	if res.PID != 1 {
		t.Fatalf("ping pid %d, want 1", res.PID)
	}
}

func TestStopStartKeepsWorkspace(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	s := attach(t, id)
	var resp api.FsWriteResponse
	err := wire.CallWithBody(ctx, s, wire.OpFsWrite, wire.FsWriteArgs{Path: "/workspace/keep.txt", Mode: 0o644},
		strings.NewReader("kept"), &resp)
	if err != nil || resp.Error != nil {
		t.Fatalf("fs.write: %v %+v", err, resp.Error)
	}
	s.Close()

	if err := testDriver.Stop(ctx, id, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if st, err := testDriver.Inspect(ctx, id); err != nil || st.Running {
		t.Fatalf("after Stop: %+v, %v", st, err)
	}
	if err := testDriver.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := execRoot(t, id, "cat", "/workspace/keep.txt"); got != "kept" {
		t.Fatalf("after restart: %q", got)
	}
	attach(t, id)
}

func TestRemoveWithWorkspace(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	ins, err := testDriver.c.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ws := ins.Config.Labels[labelWorkspace]

	if err := testDriver.Remove(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := testDriver.Inspect(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("Inspect after Remove: %v", err)
	}
	if _, err := testDriver.Attach(ctx, id); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("Attach after Remove: %v", err)
	}
	if _, err := testDriver.c.VolumeInspect(ctx, ws); !cerrdefs.IsNotFound(err) {
		t.Errorf("workspace volume %s still there: %v", ws, err)
	}
	if _, err := testDriver.c.VolumeInspect(ctx, agentVolume); err != nil {
		t.Errorf("agent volume: %v", err)
	}

	kept := create(t, newSpec())
	ins, err = testDriver.c.ContainerInspect(ctx, kept)
	if err != nil {
		t.Fatal(err)
	}
	ws = ins.Config.Labels[labelWorkspace]
	t.Cleanup(func() { removeVolume(ws) })
	if err := testDriver.Remove(ctx, kept, false); err != nil {
		t.Fatal(err)
	}
	if _, err := testDriver.c.VolumeInspect(ctx, ws); err != nil {
		t.Errorf("Remove(withWorkspace=false) dropped the workspace: %v", err)
	}
}

func TestCopyDelivery(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, copyDeliverySpec())
	s := attach(t, id)
	var res wire.PingResult
	if err := wire.Call(ctx, s, wire.OpPing, struct{}{}, &res); err != nil || res.PID != 1 {
		t.Fatalf("ping: %+v %v", res, err)
	}

	code, out := runAsAgent(t, s,
		"id -u; test -w /opt/daiv/daiv-agent && echo file-writable; test -w /opt/daiv && echo dir-writable; true")
	if code != 0 || out != "1000\n" {
		t.Errorf("as uid 1000: exit %d, %q", code, out)
	}
	if got := execRoot(t, id, "stat", "-c", "%u:%g %a", "/opt/daiv/daiv-agent", "/opt/daiv"); got != "0:0 555\n0:0 755\n" {
		t.Errorf("stat: %q", got)
	}
	ins, err := testDriver.c.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ins.Mounts {
		if m.Destination == "/opt/daiv" {
			t.Errorf("unexpected agent mount %+v", m)
		}
	}
}

func TestInitFilesOwnership(t *testing.T) {
	ctx := testCtx(t)
	s := newSpec()
	s.InitFiles = append(s.InitFiles,
		driver.InitFile{Path: "/workspace/repo", Dir: true, Mode: 0o755, UID: 1000, GID: 1000},
		driver.InitFile{Path: "/usr/local/share/ca-certificates/daiv-egress.crt", Mode: 0o644, Content: []byte("pem\n")},
	)
	id := start(t, s)

	got := execRoot(t, id, "stat", "-c", "%n %u:%g %a",
		"/workspace", "/workspace/repo", "/run/daiv-agent", "/usr/local/share/ca-certificates/daiv-egress.crt")
	want := "/workspace 1000:1000 755\n/workspace/repo 1000:1000 755\n/run/daiv-agent 1000:1000 700\n" +
		"/usr/local/share/ca-certificates/daiv-egress.crt 0:0 644\n"
	if got != want {
		t.Errorf("stat:\n%s\nwant:\n%s", got, want)
	}
	if got := execRoot(t, id, "cat", "/usr/local/share/ca-certificates/daiv-egress.crt"); got != "pem\n" {
		t.Errorf("content %q", got)
	}
	ins, err := testDriver.c.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ins.Mounts, func(m container.MountPoint) bool {
		return m.Destination == "/workspace" && m.Type == mount.TypeVolume
	}) {
		t.Errorf("/workspace is not a volume mountpoint: %+v", ins.Mounts)
	}
}

func TestPausedIsUnavailable(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	attach(t, id)
	if err := testDriver.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if st, err := testDriver.Inspect(ctx, id); err != nil || !st.Paused {
		t.Fatalf("Inspect paused: %+v, %v", st, err)
	}
	if _, err := testDriver.Attach(ctx, id); !errors.Is(err, driver.ErrUnavailable) {
		t.Errorf("Attach on paused: %v", err)
	}
	if _, _, err := testDriver.ExecRoot(ctx, id, []string{"true"}, nil); !errors.Is(err, driver.ErrUnavailable) {
		t.Errorf("ExecRoot on paused: %v", err)
	}
	if err := testDriver.Unpause(ctx, id); err != nil {
		t.Fatal(err)
	}
	attach(t, id)
}

func TestPausedCanBeStoppedAndRemoved(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	if err := testDriver.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := testDriver.Stop(ctx, id, 5*time.Second); err != nil {
		t.Fatalf("Stop paused: %v", err)
	}
	if st, err := testDriver.Inspect(ctx, id); err != nil || st.Running || st.Paused {
		t.Fatalf("after Stop: %+v, %v", st, err)
	}
	if err := testDriver.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := testDriver.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := testDriver.Remove(ctx, id, true); err != nil {
		t.Fatalf("Remove paused: %v", err)
	}
}

func TestExecRoot(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	code, out, err := testDriver.ExecRoot(ctx, id, []string{"sh", "-c", "id -u; cat; echo err >&2; exit 3"}, strings.NewReader("in\n"))
	if err != nil || code != 3 || string(out) != "0\nin\nerr\n" {
		t.Errorf("ExecRoot = %d, %q, %v", code, out, err)
	}
	code, out, err = testDriver.ExecRoot(ctx, id, []string{"/no/such/binary"}, nil)
	if err != nil || code == 0 {
		t.Errorf("missing binary = %d, %q, %v", code, out, err)
	}
	code, out, err = testDriver.ExecRoot(ctx, id, []string{"head", "-c", "3000000", "/dev/zero"}, nil)
	if err != nil || code != 0 || len(out) != execOutputCap {
		t.Errorf("large output = %d, %d bytes, %v", code, len(out), err)
	}
}

func TestAttachMissingBinaryIsUnavailable(t *testing.T) {
	id := start(t, copyDeliverySpec())
	attach(t, id)
	execRoot(t, id, "rm", driver.AgentPath)
	_, err := testDriver.Attach(testCtx(t), id)
	if !errors.Is(err, driver.ErrUnavailable) || !strings.Contains(err.Error(), driver.AgentPath) {
		t.Fatalf("Attach without agent binary: %v", err)
	}
}

func TestAttachEndIsUnavailable(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	attach(t, id)
	rwc, err := testDriver.Attach(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rwc.Close()
	go func() { _ = testDriver.Stop(context.Background(), id, 10*time.Second) }()
	if n, err := rwc.Read(make([]byte, 1)); n != 0 || !errors.Is(err, driver.ErrUnavailable) {
		t.Fatalf("read after the agent stopped: %d, %v", n, err)
	}
}

func TestEnsureAgentConcurrent(t *testing.T) {
	ctx := testCtx(t)
	version := "test-" + randomHex(8)
	name := agentVolumePrefix + version
	t.Cleanup(func() { removeVolume(name) })
	bins := map[string][]byte{"daiv-agent": agentBin}

	var wg sync.WaitGroup
	vols, errs := make([]string, 3), make([]error, 3)
	for i := range vols {
		wg.Go(func() { vols[i], errs[i] = testDriver.EnsureAgent(ctx, version, bins) })
	}
	wg.Wait()
	for i := range vols {
		if errs[i] != nil || vols[i] != name {
			t.Fatalf("EnsureAgent #%d = %q, %v", i, vols[i], errs[i])
		}
	}
	if v, err := testDriver.EnsureAgent(ctx, version, bins); err != nil || v != name {
		t.Fatalf("EnsureAgent again = %q, %v", v, err)
	}
	vol, err := testDriver.c.VolumeInspect(ctx, name)
	if err != nil || vol.Labels[labelKind] != "agent" {
		t.Fatalf("agent volume %+v, %v", vol.Labels, err)
	}
	helpers, err := testDriver.c.ContainerList(ctx, container.ListOptions{All: true,
		Filters: filters.NewArgs(filters.Arg("name", helperPrefix+version))})
	if err != nil || len(helpers) != 0 {
		t.Fatalf("helpers left behind: %d, %v", len(helpers), err)
	}

	s := newSpec()
	s.AgentVolume = name
	id := start(t, s)
	got := execRoot(t, id, "stat", "-c", "%u:%g %a %s", driver.AgentPath)
	if want := fmt.Sprintf("0:0 555 %d\n", len(agentBin)); got != want {
		t.Errorf("agent binary %q, want %q", got, want)
	}
	sum := md5.Sum(agentBin)
	if got := execRoot(t, id, "md5sum", driver.AgentPath); !strings.HasPrefix(got, hex.EncodeToString(sum[:])) {
		t.Errorf("agent binary content differs: %s", got)
	}
	attach(t, id)
}

func TestInspectReportsFinishedAtAndWorkspace(t *testing.T) {
	ctx := testCtx(t)
	id := start(t, newSpec())
	st, err := testDriver.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(st.Created); d < -time.Minute || d > time.Minute {
		t.Errorf("Created = %v, want within a minute of now", st.Created)
	}
	if !st.FinishedAt.IsZero() {
		t.Errorf("running sandbox FinishedAt = %v, want zero", st.FinishedAt)
	}
	if !strings.HasPrefix(st.Workspace, workspacePrefix) {
		t.Errorf("Workspace = %q, want %q prefix", st.Workspace, workspacePrefix)
	}
	if err := testDriver.Stop(ctx, id, time.Second); err != nil {
		t.Fatal(err)
	}
	st, err = testDriver.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(st.FinishedAt); d < -time.Minute || d > time.Minute {
		t.Errorf("FinishedAt = %v, want within a minute of now", st.FinishedAt)
	}
}

func TestListReportsWorkspace(t *testing.T) {
	ctx := testCtx(t)
	id := create(t, newSpec())
	want, err := testDriver.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	states, err := testDriver.List(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range states {
		if st.ID == id {
			if st.Workspace == "" || st.Workspace != want.Workspace {
				t.Errorf("List Workspace = %q, want %q", st.Workspace, want.Workspace)
			}
			if d := time.Since(st.Created); d < -time.Minute || d > time.Minute {
				t.Errorf("List Created = %v, want within a minute of now", st.Created)
			}
			return
		}
	}
	t.Fatalf("sandbox %s not listed", id)
}

func TestListBrowsersByNode(t *testing.T) {
	ctx := testCtx(t)
	other := newBrowserSpec()
	other.Node = testNode + "-other"
	mine := newBrowserSpec()
	id := createBrowser(t, mine)
	createBrowser(t, other)

	refs, err := testDriver.ListBrowsers(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].ID != id || refs[0].SessionID != mine.SessionID {
		t.Fatalf("ListBrowsers = %+v, want only {%s %s}", refs, id, mine.SessionID)
	}
}

func TestListAndRemoveWorkspaces(t *testing.T) {
	ctx := testCtx(t)
	id := create(t, newSpec())
	st, err := testDriver.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ws := st.Workspace
	t.Cleanup(func() { removeVolume(ws) })

	foreign := ws + "-other-node"
	if _, err := testDriver.c.VolumeCreate(ctx, volume.CreateOptions{
		Name:   foreign,
		Labels: map[string]string{labelKind: kindWorkspace, labelNode: testNode + "-other"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeVolume(foreign) })

	list, err := testDriver.ListWorkspaces(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range list {
		if w.Name == foreign {
			t.Errorf("ListWorkspaces(%s) returned another node's volume %s", testNode, foreign)
		}
		if w.Name == ws {
			found = true
			if w.CreatedAt.IsZero() {
				t.Error("CreatedAt is zero")
			}
		}
	}
	if !found {
		t.Fatalf("workspace %s not listed: %+v", ws, list)
	}

	if err := testDriver.Remove(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if err := testDriver.RemoveWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := testDriver.c.VolumeInspect(ctx, ws); !cerrdefs.IsNotFound(err) {
		t.Errorf("workspace %s still there: %v", ws, err)
	}
	if err := testDriver.RemoveWorkspace(ctx, ws); err != nil {
		t.Errorf("second RemoveWorkspace = %v, want nil", err)
	}
}
