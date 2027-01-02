package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/egress"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

func testConfig() Config {
	return Config{
		Node: "node-a", Runtime: "runsc", RunUID: os.Getuid(), RunGID: os.Getgid(), PidsLimit: 512,
		AgentDelivery: DeliveryVolume, AgentVolume: "daiv-sandbox-agent-test", LockWait: 30 * time.Second,
		LinkKeepAlive: wire.DefaultKeepAlive, LinkWriteTimeout: wire.DefaultWriteTimeout, DefaultCpus: 2,
	}
}

func openStore(t *testing.T) *egress.Store {
	t.Helper()
	s, err := egress.OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newTestManager(t *testing.T, cfg Config) (*Manager, *fakeDriver) {
	t.Helper()
	f := newFakeDriver(t)
	return NewManager(cfg, f, openStore(t), nil), f
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func create(t *testing.T, m *Manager, req api.StartSessionRequest) (id, cid string) {
	t.Helper()
	if req.BaseImage == "" {
		req.BaseImage = "alpine:latest"
	}
	id, err := m.Create(testCtx(t), req)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, cid, err = sessionid.Parse(id)
	if err != nil {
		t.Fatalf("Create returned %q: %v", id, err)
	}
	return id, cid
}

func lsWorkspace(t *testing.T, m *Manager, id string) []string {
	t.Helper()
	var ls api.FsLsResponse
	if err := m.Call(testCtx(t), id, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &ls); err != nil {
		t.Fatalf("fs.ls: %v", err)
	}
	if ls.Error != nil {
		t.Fatalf("fs.ls error: %+v", ls.Error)
	}
	var paths []string
	for _, e := range ls.Entries {
		paths = append(paths, e.Path)
	}
	slices.Sort(paths)
	return paths
}

func attaches(f *fakeDriver) int { return f.read(func(f *fakeDriver) int { return f.attaches }) }

var workspaceDirs = []string{"/workspace/repo", "/workspace/repos", "/workspace/skills", "/workspace/tmp"}

func TestCreateAndCall(t *testing.T) {
	m, _ := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	if !strings.HasPrefix(id, "node-a.") {
		t.Fatalf("session id %q lacks the node prefix", id)
	}
	if got := lsWorkspace(t, m, id); !slices.Equal(got, workspaceDirs) {
		t.Fatalf("fs.ls /workspace = %v, want %v", got, workspaceDirs)
	}
}

func TestCreateSpec(t *testing.T) {
	mem, cpus := int64(1<<30), 1.5
	req := api.StartSessionRequest{Environment: map[string]string{"A": "1"}, MemoryBytes: &mem, Cpus: &cpus}
	uid, gid := os.Getuid(), os.Getgid()
	for _, delivery := range []string{DeliveryVolume, DeliveryCopy} {
		t.Run(delivery, func(t *testing.T) {
			cfg := testConfig()
			cfg.AgentDelivery, cfg.AgentBinary = delivery, []byte("agent-bytes")
			m, f := newTestManager(t, cfg)
			_, cid := create(t, m, req)
			s := f.container(cid).spec
			want := driver.SandboxSpec{
				Image: "alpine:latest", Node: "node-a", Runtime: "runsc", User: fmt.Sprintf("%d:%d", uid, gid),
				MemoryBytes: 1 << 30, NanoCPUs: 1_500_000_000, PidsLimit: 512,
			}
			if s.Image != want.Image || s.Node != want.Node || s.Runtime != want.Runtime || s.User != want.User ||
				s.MemoryBytes != want.MemoryBytes || s.NanoCPUs != want.NanoCPUs || s.PidsLimit != want.PidsLimit ||
				s.Env["A"] != "1" || len(s.Env) != 1 {
				t.Fatalf("spec %+v, want %+v with Env A=1", s, want)
			}
			files := map[string]driver.InitFile{}
			for _, f := range s.InitFiles {
				files[f.Path] = f
			}
			for _, d := range append([]string{"/workspace"}, workspaceDirs...) {
				if f := files[d]; !f.Dir || f.Mode != 0o755 || f.UID != uid || f.GID != gid {
					t.Errorf("init file %s = %+v", d, f)
				}
			}
			if f := files["/run/daiv-agent"]; !f.Dir || f.Mode != 0o700 || f.UID != uid || f.GID != gid {
				t.Errorf("init file /run/daiv-agent = %+v", f)
			}
			if f := files["/home/daiv-sandbox"]; !f.Dir || f.Mode != 0o755 || f.UID != uid || f.GID != gid {
				t.Errorf("init file /home/daiv-sandbox = %+v", f)
			}
			dir, bin := files[driver.AgentDir], files[driver.AgentPath]
			switch delivery {
			case DeliveryVolume:
				if s.AgentVolume != "daiv-sandbox-agent-test" || len(s.InitFiles) != 7 {
					t.Errorf("volume delivery: agent volume %q, %d init files", s.AgentVolume, len(s.InitFiles))
				}
			case DeliveryCopy:
				if s.AgentVolume != "" || len(s.InitFiles) != 9 {
					t.Errorf("copy delivery: agent volume %q, %d init files", s.AgentVolume, len(s.InitFiles))
				}
				if !dir.Dir || dir.Mode != 0o755 || dir.UID != 0 || dir.GID != 0 {
					t.Errorf("init file %s = %+v", driver.AgentDir, dir)
				}
				if bin.Dir || bin.Mode != 0o555 || bin.UID != 0 || bin.GID != 0 || string(bin.Content) != "agent-bytes" {
					t.Errorf("init file %s = %+v", driver.AgentPath, bin)
				}
			}
			if n := f.read(func(f *fakeDriver) int { return f.execRoots }); n != 0 {
				t.Errorf("%d root execs for a session without egress", n)
			}
		})
	}
}

func TestCreateSpecCPUQuota(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		name string
		def  float64
		cpus *float64
		want int64
	}{
		{"default applies without cpus", 2, nil, 2e9},
		{"explicit cpus wins", 2, f(1.5), 1.5e9},
		{"zero cpus falls back to default", 2, f(0), 2e9},
		{"no default and no cpus", 0, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.DefaultCpus = tc.def
			m, fd := newTestManager(t, cfg)
			_, cid := create(t, m, api.StartSessionRequest{Cpus: tc.cpus})
			if got := fd.container(cid).spec.NanoCPUs; got != tc.want {
				t.Fatalf("NanoCPUs = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestReattachAfterDrop(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, cid := create(t, m, api.StartSessionRequest{})
	lsWorkspace(t, m, id)
	f.drop(cid)
	if got := lsWorkspace(t, m, id); !slices.Equal(got, workspaceDirs) {
		t.Fatalf("fs.ls after drop = %v", got)
	}
	if n := attaches(f); n != 2 {
		t.Fatalf("%d attaches, want 2", n)
	}
}

func TestReattachFailsTwice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(f *fakeDriver)
	}{
		{"attach error", func(f *fakeDriver) { f.attachErr = fmt.Errorf("%w: attach exited 1", driver.ErrUnavailable) }},
		{"dead attach", func(f *fakeDriver) { f.deadAttaches = 100 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, testConfig())
			id, _ := create(t, m, api.StartSessionRequest{})
			restarted := NewManager(m.cfg, f, m.store, nil)
			f.set(tc.inject)
			before := attaches(f)
			var ls api.FsLsResponse
			err := restarted.Call(testCtx(t), id, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &ls)
			if !errors.Is(err, driver.ErrUnavailable) {
				t.Fatalf("Call = %v, want driver.ErrUnavailable", err)
			}
			if n := attaches(f) - before; n != 2 {
				t.Fatalf("%d attaches, want 2", n)
			}
		})
	}
}

func TestRemoteErrorNotRetried(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	err := m.Call(testCtx(t), id, "bogus", nil, nil)
	var re *wire.RemoteError
	if !errors.As(err, &re) || re.Code != wire.CodeUnknownOp {
		t.Fatalf("Call(bogus) = %v, want remote %s", err, wire.CodeUnknownOp)
	}
	if n := attaches(f); n != 1 {
		t.Fatalf("%d attaches, want 1", n)
	}
}

func startAppend(t *testing.T, m *Manager, id string) error {
	t.Helper()
	var started api.ExecStartResponse
	return m.Call(testCtx(t), id, wire.OpExecStart, wire.ExecStartArgs{Command: "echo run >> runs"}, &started)
}

// runs waits for the first run of startAppend's command and returns the file once a duplicate
// would also have landed.
func runs(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, "repo", "runs")
	for deadline := time.Now().Add(5 * time.Second); ; {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			time.Sleep(200 * time.Millisecond)
			data, _ = os.ReadFile(path)
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNonIdempotentNotRetriedAfterDelivery(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, cid := create(t, m, api.StartSessionRequest{})
	f.dropNextReply(`"exec_id"`)
	before := attaches(f)
	if err := startAppend(t, m, id); !errors.Is(err, driver.ErrUnavailable) {
		t.Fatalf("exec.start whose reply was lost = %v, want driver.ErrUnavailable", err)
	}
	if n := attaches(f) - before; n != 0 {
		t.Fatalf("exec.start was retried on %d new attaches", n)
	}
	if got := runs(t, f.container(cid).root); got != "run\n" {
		t.Fatalf("command ran %d times", strings.Count(got, "run"))
	}
	lsWorkspace(t, m, id)
}

func TestReadOnlyRetriedAfterDelivery(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	f.dropNextReply(`"entries"`)
	before := attaches(f)
	if got := lsWorkspace(t, m, id); !slices.Equal(got, workspaceDirs) {
		t.Fatalf("fs.ls = %v", got)
	}
	if n := attaches(f) - before; n != 1 {
		t.Fatalf("%d new attaches, want 1 retry", n)
	}
}

func TestNonIdempotentRetriedWhenNeverSent(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, cid := create(t, m, api.StartSessionRequest{})
	f.drop(cid)
	before := attaches(f)
	if err := startAppend(t, m, id); err != nil {
		t.Fatalf("exec.start on a session whose attach was already dead = %v", err)
	}
	if n := attaches(f) - before; n != 1 {
		t.Fatalf("%d new attaches, want 1", n)
	}
	if got := runs(t, f.container(cid).root); got != "run\n" {
		t.Fatalf("command ran %d times", strings.Count(got, "run"))
	}
}

func TestExecGetReadsBody(t *testing.T) {
	m, _ := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	ctx := testCtx(t)
	var started api.ExecStartResponse
	if err := m.Call(ctx, id, wire.OpExecStart, wire.ExecStartArgs{Command: "echo hi"}, &started); err != nil {
		t.Fatal(err)
	}
	var st api.ExecStatus
	if err := m.Call(ctx, id, wire.OpExecGet, wire.ExecGetArgs{ExecID: started.ExecID, WaitSeconds: 5}, &st); err != nil {
		t.Fatal(err)
	}
	if st.State != "exited" || st.Output != "hi\n" || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Fatalf("exec.get = %+v", st)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func readFile(t *testing.T, m *Manager, id, path string) string {
	t.Helper()
	var rd api.FsReadResponse
	if err := m.Call(testCtx(t), id, wire.OpFsRead, api.FsReadRequest{Path: path}, &rd); err != nil || rd.Content == nil {
		t.Fatalf("fs.read %s: %v, %+v", path, err, rd.Error)
	}
	return *rd.Content
}

func TestCallWithBody(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	ctx := testCtx(t)
	write := func(m *Manager, path string, body io.Reader) error {
		var wr api.FsWriteResponse
		err := m.CallWithBody(ctx, id, wire.OpFsWrite, wire.FsWriteArgs{Path: path}, body, &wr)
		if err == nil && wr.Error != nil {
			t.Fatalf("fs.write %s: %+v", path, wr.Error)
		}
		return err
	}

	if err := write(m, "/workspace/repo/a.txt", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, m, id, "/workspace/repo/a.txt"); got != "hi" {
		t.Fatalf("a.txt = %q", got)
	}
	if err := write(m, "/workspace/repo/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	readFile(t, m, id, "/workspace/repo/empty.txt")

	boom := errors.New("upload aborted")
	before := attaches(f)
	if err := write(m, "/workspace/repo/b.txt", failingReader{boom}); !errors.Is(err, boom) {
		t.Fatalf("fs.write with a failing body = %v, want %v", err, boom)
	}
	if n := attaches(f) - before; n != 0 {
		t.Fatalf("a body read error caused %d attaches", n)
	}

	restarted := NewManager(m.cfg, f, m.store, nil)
	f.set(func(f *fakeDriver) { f.deadAttaches = 1 })
	before = attaches(f)
	if err := write(restarted, "/workspace/repo/c.txt", bytes.NewReader([]byte("retried"))); err != nil {
		t.Fatal(err)
	}
	if n := attaches(f) - before; n != 2 {
		t.Fatalf("%d attaches, want 2", n)
	}
	if got := readFile(t, m, id, "/workspace/repo/c.txt"); got != "retried" {
		t.Fatalf("c.txt = %q", got)
	}
}

func TestStopUsesConfiguredTimeout(t *testing.T) {
	cfg := testConfig()
	cfg.StopTimeout = 2 * time.Second
	m, f := newTestManager(t, cfg)
	id, _ := create(t, m, api.StartSessionRequest{})
	if err := m.Stop(testCtx(t), id); err != nil {
		t.Fatal(err)
	}
	var got []time.Duration
	f.set(func(f *fakeDriver) { got = f.stopTimeouts })
	if len(got) != 1 || got[0] != 2*time.Second {
		t.Fatalf("Stop timeouts = %v, want [2s]", got)
	}
}

func TestEnsureRestartsStopped(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	id, cid := create(t, m, api.StartSessionRequest{})
	ctx := testCtx(t)
	lsWorkspace(t, m, id)
	if err := m.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if f.container(cid).running {
		t.Fatal("Stop left the sandbox running")
	}

	type counts struct{ starts, initCopies, execRoots int }
	snapshot := func() (c counts) {
		f.set(func(f *fakeDriver) { c = counts{f.starts, f.initCopies, f.execRoots} })
		return c
	}
	before := snapshot()
	if err := m.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	after := snapshot()
	if after.starts != before.starts+1 || after.initCopies != before.initCopies || after.execRoots != before.execRoots {
		t.Fatalf("Ensure: before %+v, after %+v; want one start and nothing re-bootstrapped", before, after)
	}
	if got := lsWorkspace(t, m, id); !slices.Equal(got, workspaceDirs) {
		t.Fatalf("fs.ls after restart = %v", got)
	}

	if err := m.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := snapshot().starts; n != after.starts {
		t.Fatalf("Ensure on a running sandbox started it again (%d starts)", n)
	}

	if err := f.Pause(ctx, cid); err != nil {
		t.Fatal(err)
	}
	if err := m.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	if f.container(cid).paused {
		t.Fatal("Ensure left the sandbox paused")
	}
	lsWorkspace(t, m, id)
}

func TestConcurrentCallsQueue(t *testing.T) {
	m, _ := newTestManager(t, testConfig())
	id, _ := create(t, m, api.StartSessionRequest{})
	var locks Locks
	ctx := testCtx(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			release, err := locks.Acquire(ctx, id, m.cfg.LockWait)
			if err != nil {
				errs <- err
				return
			}
			defer release()
			var ls api.FsLsResponse
			if err := m.Call(ctx, id, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &ls); err != nil {
				errs <- err
			}
			time.Sleep(100 * time.Millisecond)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestLockTimeout(t *testing.T) {
	var locks Locks
	ctx := testCtx(t)
	release, err := locks.Acquire(ctx, "s", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := locks.Acquire(ctx, "s", 200*time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Fatalf("Acquire on a held lock = %v, want ErrBusy", err)
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("ErrBusy after %v, before the lock wait", d)
	}
	other, err := locks.Acquire(ctx, "t", 0)
	if err != nil {
		t.Fatalf("another session's lock: %v", err)
	}
	other()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := locks.Acquire(cctx, "s", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with a cancelled ctx = %v", err)
	}
	release()
	release()
	again, err := locks.Acquire(ctx, "s", 0)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	again()
}

func TestOtherNodeIgnored(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	ctx := testCtx(t)
	own, ownCID := create(t, m, api.StartSessionRequest{})

	foreign, err := f.Create(ctx, driver.SandboxSpec{Node: "node-b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	alias := randomContainerID()
	f.alias(alias, ownCID)

	ids := map[string]string{
		"other node prefix":     sessionid.Format("node-b", ownCID),
		"other node's sandbox":  sessionid.Format("node-a", foreign),
		"name Docker resolves":  sessionid.Format("node-a", alias),
		"unknown container":     sessionid.Format("node-a", randomContainerID()),
		"short container id":    "node-a." + ownCID[:12],
		"malformed":             "node-a.zz",
		"container id, no node": ownCID,
	}
	allow := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow"}}
	for name, id := range ids {
		t.Run(name, func(t *testing.T) {
			var ls api.FsLsResponse
			ops := map[string]error{
				"Call":         m.Call(ctx, id, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &ls),
				"CallWithBody": m.CallWithBody(ctx, id, wire.OpFsWrite, wire.FsWriteArgs{Path: "/workspace/x"}, nil, nil),
				"Ensure":       m.Ensure(ctx, id),
				"Stop":         m.Stop(ctx, id),
				"Remove":       m.Remove(ctx, id),
				"SetEgress":    m.SetEgress(ctx, id, allow),
			}
			for op, err := range ops {
				if !errors.Is(err, ErrSessionNotFound) {
					t.Errorf("%s(%q) = %v, want ErrSessionNotFound", op, id, err)
				}
			}
		})
	}
	if c := f.container(foreign); c == nil || !c.running {
		t.Fatal("node-a touched node-b's sandbox")
	}
	if got := lsWorkspace(t, m, own); !slices.Equal(got, workspaceDirs) {
		t.Fatalf("own session after the probes: %v", got)
	}
}

func TestEgressWithoutCA(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	req := api.StartSessionRequest{BaseImage: "alpine:latest", Egress: &api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow"}}}
	if _, err := m.Create(testCtx(t), req); !errors.Is(err, ErrEgressUnavailable) {
		t.Fatalf("Create = %v, want ErrEgressUnavailable", err)
	}
	if n := f.read(func(f *fakeDriver) int { return len(f.created) }); n != 0 {
		t.Fatalf("%d sandboxes created", n)
	}
}

func TestFrameTap(t *testing.T) {
	cfg := testConfig()
	cfg.FrameTapFile = filepath.Join(t.TempDir(), "tap")
	m, _ := newTestManager(t, cfg)
	id, _ := create(t, m, api.StartSessionRequest{})
	lsWorkspace(t, m, id)
	data, err := os.ReadFile(cfg.FrameTapFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"op":"fs.ls"`)) {
		t.Fatalf("tap file (%d bytes) lacks the fs.ls request", len(data))
	}
}

func TestCount(t *testing.T) {
	m, f := newTestManager(t, testConfig())
	ctx := testCtx(t)
	stopped, _ := create(t, m, api.StartSessionRequest{})
	_, paused := create(t, m, api.StartSessionRequest{})
	create(t, m, api.StartSessionRequest{})
	other, err := f.Create(ctx, driver.SandboxSpec{Node: "node-b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(ctx, other); err != nil {
		t.Fatal(err)
	}
	want := func(n int) {
		t.Helper()
		if got, err := m.Count(ctx); err != nil || got != n {
			t.Fatalf("Count = %d, %v; want %d", got, err, n)
		}
	}
	want(3)
	if err := m.Stop(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	if err := f.Pause(ctx, paused); err != nil {
		t.Fatal(err)
	}
	want(2)
	if err := m.Ensure(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	want(3)
}

type egressRig struct {
	m     *Manager
	f     *fakeDriver
	store *egress.Store
	ca    []byte
}

func newTestCA(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func newEgressRig(t *testing.T, upstream string) *egressRig {
	t.Helper()
	certPEM, keyPEM := newTestCA(t)
	dir := t.TempDir()
	cfg := testConfig()
	cfg.CACertFile, cfg.CAKeyFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if err := os.WriteFile(cfg.CACertFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.CAKeyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	dial := func(ctx context.Context, _ string, _ bool) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", upstream)
	}
	proxy, err := egress.NewProxy(store, certPEM, keyPEM, dial, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeDriver(t)
	return &egressRig{m: NewManager(cfg, f, store, proxy), f: f, store: store, ca: certPEM}
}

func allowAll() *api.EgressConfigRequest {
	return &api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow"}}
}

// sandboxGet sends a plain HTTP request to the agent's egress listener, as a sandbox process would.
func sandboxGet(t *testing.T, addr, url string) (int, string) {
	t.Helper()
	var c net.Conn
	var err error
	for deadline := time.Now().Add(5 * time.Second); ; {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("egress listener %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: upstream.sandbox.test\r\nConnection: close\r\n\r\n", url)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("egress response: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("egress body: %v", err)
	}
	return resp.StatusCode, string(body)
}

func TestEgressSession(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "upstream saw %s", r.URL.Path)
	}))
	defer upstream.Close()
	rig := newEgressRig(t, upstream.Listener.Addr().String())
	id, cid := create(t, rig.m, api.StartSessionRequest{Egress: allowAll()})

	c := rig.f.container(cid)
	var ca *driver.InitFile
	for i, f := range c.spec.InitFiles {
		if f.Path == "/usr/local/share/ca-certificates/daiv-egress.crt" {
			ca = &c.spec.InitFiles[i]
		}
	}
	if ca == nil || ca.Dir || ca.Mode != 0o644 || ca.UID != 0 || ca.GID != 0 || !bytes.Equal(ca.Content, rig.ca) {
		t.Fatalf("CA init file = %+v", ca)
	}
	var argv [][]string
	rig.f.set(func(f *fakeDriver) { argv = f.execArgv })
	if len(argv) != 1 || !slices.Equal(argv[0], []string{"update-ca-certificates"}) {
		t.Fatalf("root execs %q, want one update-ca-certificates", argv)
	}
	if _, ok := rig.store.Get(id); !ok {
		t.Fatal("no egress policy stored under the session id")
	}
	if env := rig.m.ExecEnv(id); env["SSL_CERT_FILE"] != "/etc/ssl/certs/ca-certificates.crt" || env["HTTPS_PROXY"] == "" {
		t.Fatalf("ExecEnv = %v", env)
	}

	code, body := sandboxGet(t, c.egress, "http://upstream.sandbox.test/hello")
	if code != http.StatusOK || body != "upstream saw /hello" {
		t.Fatalf("egress GET = %d %q", code, body)
	}

	plain, _ := create(t, rig.m, api.StartSessionRequest{})
	if env := rig.m.ExecEnv(plain); env != nil {
		t.Fatalf("ExecEnv of a session without egress = %v", env)
	}
}

func TestEgressCreateFailures(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	ctx := testCtx(t)

	deny := &api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny"}}
	_, err := rig.m.Create(ctx, api.StartSessionRequest{BaseImage: "img", Egress: deny})
	if !errors.Is(err, api.ErrPermitsNothing) || !errors.Is(err, ErrInvalidEgress) || err.Error() != api.ErrPermitsNothing.Error() {
		t.Fatalf("Create(deny, no rules) = %v, want ErrPermitsNothing", err)
	}
	if n := rig.f.read(func(f *fakeDriver) int { return len(f.created) }); n != 0 {
		t.Fatalf("an invalid policy created %d sandboxes", n)
	}

	rig.f.set(func(f *fakeDriver) { f.execCode = 1 })
	if _, err := rig.m.Create(ctx, api.StartSessionRequest{BaseImage: "img", Egress: allowAll()}); err == nil {
		t.Fatal("Create succeeded although update-ca-certificates failed")
	}
	var created []string
	rig.f.set(func(f *fakeDriver) { created = f.created })
	if len(created) != 1 || rig.f.container(created[0]) != nil {
		t.Fatalf("created %v; the failed sandbox must be removed", created)
	}
	if _, ok := rig.store.Get(sessionid.Format("node-a", created[0])); ok {
		t.Fatal("the failed session's egress policy was kept")
	}
}

func TestSetEgress(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	ctx := testCtx(t)
	id, _ := create(t, rig.m, api.StartSessionRequest{Egress: allowAll()})
	plain, _ := create(t, rig.m, api.StartSessionRequest{})

	only := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny", Rules: []api.EgressRule{{Host: "example.com"}}}}
	if err := rig.m.SetEgress(ctx, id, only); err != nil {
		t.Fatal(err)
	}
	ev, ok := rig.store.Get(id)
	if !ok || !ev.Evaluate("example.com", "GET", nil).Allow || ev.Evaluate("other.example", "GET", nil).Allow {
		t.Fatal("SetEgress did not replace the stored policy")
	}
	if err := rig.m.SetEgress(ctx, plain, only); !errors.Is(err, ErrNoEgress) {
		t.Fatalf("SetEgress on a session without egress = %v, want ErrNoEgress", err)
	}
	empty := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny"}}
	if err := rig.m.SetEgress(ctx, id, empty); !errors.Is(err, api.ErrPermitsNothing) || !errors.Is(err, ErrInvalidEgress) {
		t.Fatalf("SetEgress(deny, no rules) = %v", err)
	}
}

// The tunnel crosses a real yamux link, where Close alone only half-closes.
func TestSetEgressClosesRevokedTunnel(t *testing.T) {
	port, _ := echoListener(t, "127.0.0.1:0")
	target := fmt.Sprintf("127.0.0.1:%d", port)
	rig := newEgressRig(t, target)
	ctx := testCtx(t)
	policy := func(hosts ...string) api.EgressConfigRequest {
		p := api.EgressPolicy{Default: "deny", Intercept: "credentialed"}
		for _, h := range hosts {
			p.Rules = append(p.Rules, api.EgressRule{Host: h})
		}
		return api.EgressConfigRequest{Policy: p}
	}
	open := policy("127.0.0.1")
	id, cid := create(t, rig.m, api.StartSessionRequest{Egress: &open})

	var c net.Conn
	waitFor(t, 5*time.Second, func() bool {
		var err error
		c, err = net.Dial("tcp", rig.f.container(cid).egress)
		return err == nil
	})
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\n\r\n", target)
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT = %v, %v", resp, err)
	}
	echoes := func() {
		t.Helper()
		buf := make([]byte, 4)
		if _, err := c.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("tunnel echoed %q, %v", buf, err)
		}
	}
	echoes()
	if err := rig.m.SetEgress(ctx, id, policy("192.0.2.1", "127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	echoes()
	if err := rig.m.SetEgress(ctx, id, policy("192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	if n, err := br.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read on the revoked tunnel = %d, %v; want EOF", n, err)
	}
	l := rig.m.current(id)
	if l == nil {
		t.Fatal("the update dropped the session's link")
	}
	waitFor(t, 5*time.Second, func() bool { return len(l.slots) == 0 })
}

func TestRemove(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	ctx := testCtx(t)
	id, cid := create(t, rig.m, api.StartSessionRequest{Egress: allowAll()})
	if err := rig.m.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if rig.f.container(cid) != nil {
		t.Fatal("sandbox not removed")
	}
	if _, ok := rig.store.Get(id); ok {
		t.Fatal("egress policy not deleted")
	}
	if env := rig.m.ExecEnv(id); env != nil {
		t.Fatalf("ExecEnv after Remove = %v", env)
	}
	var ls api.FsLsResponse
	if err := rig.m.Call(ctx, id, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &ls); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Call after Remove = %v", err)
	}
	if err := rig.m.Remove(ctx, id); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("second Remove = %v", err)
	}
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t
}

func clockedAPI(t *testing.T) (*apiRig, *testClock) {
	t.Helper()
	cfg := testConfig()
	cfg.LockWait = 100 * time.Millisecond
	m, f := newTestManager(t, cfg)
	clock := &testClock{t: time.Unix(1_700_000_000, 0)}
	m.now = clock.Now
	return serveAPI(t, m, f), clock
}

func wantSeen(t *testing.T, m *Manager, id string, want time.Time) {
	t.Helper()
	if got, ok := m.lastSeen(id); !ok || !got.Equal(want) {
		t.Fatalf("lastSeen(%s) = %v, %v; want %v", id, got, ok, want)
	}
}

func TestSessionRequestStampsActivity(t *testing.T) {
	a, clock := clockedAPI(t)
	id := a.createSession(api.StartSessionRequest{})
	a.m.forgetActivity(id)
	if _, ok := a.m.lastSeen(id); ok {
		t.Fatal("forgetActivity left a stamp")
	}
	now := clock.Advance(time.Minute)
	a.expect(200, "POST", "/session/"+id+"/fs/ls", api.FsLsRequest{Path: "/workspace/repo"})
	wantSeen(t, a.m, id, now)
}

func TestReleaseStampsActivity(t *testing.T) {
	a, clock := clockedAPI(t)
	id := a.createSession(api.StartSessionRequest{})
	acquired := clock.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.send("POST", "/session/"+id+"/", api.RunRequest{Commands: []string{"sleep 0.3"}})
	}()
	time.Sleep(100 * time.Millisecond)
	ended := clock.Advance(time.Hour)
	<-done
	wantSeen(t, a.m, id, ended)
	if ended.Equal(acquired) {
		t.Fatal("the clock did not move")
	}
}

func TestExecGetStampsActivity(t *testing.T) {
	a, clock := clockedAPI(t)
	id := a.createSession(api.StartSessionRequest{})
	started := decode[api.ExecStartResponse](t, a.expect(200, "POST", "/session/"+id+"/exec/", api.ExecStartRequest{Command: "true"}))
	now := clock.Advance(time.Minute)
	a.expect(200, "GET", "/session/"+id+"/exec/"+started.ExecID, nil)
	wantSeen(t, a.m, id, now)
}

func TestFailedLockStampsNothing(t *testing.T) {
	a, clock := clockedAPI(t)
	id := a.createSession(api.StartSessionRequest{})
	before := clock.Now()
	a.m.touch(id)
	release, err := a.m.locks.Acquire(testCtx(t), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	clock.Advance(time.Hour)
	a.expect(409, "GET", "/session/"+id+"/", nil)
	wantSeen(t, a.m, id, before)
}

func TestDeleteForgetsActivity(t *testing.T) {
	a, _ := clockedAPI(t)
	id := a.createSession(api.StartSessionRequest{})
	if _, ok := a.m.lastSeen(id); !ok {
		t.Fatal("a created session has no activity")
	}
	a.expect(204, "DELETE", "/session/"+id+"/?force=true", nil)
	if _, ok := a.m.lastSeen(id); ok {
		t.Fatal("lastSeen still reports a removed session")
	}
}

func TestStopKeepsActivity(t *testing.T) {
	a, _ := clockedAPI(t)
	id := a.createSession(api.StartSessionRequest{})
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if _, ok := a.m.lastSeen(id); !ok {
		t.Fatal("stopping a session dropped its activity")
	}
}

func TestUnknownSessionLeavesNoActivity(t *testing.T) {
	a, _ := clockedAPI(t)
	for name, id := range map[string]string{
		"well-formed": sessionid.Format("node-a", randomContainerID()),
		"malformed":   "not-an-id",
	} {
		a.expect(404, "POST", "/session/"+id+"/fs/ls", api.FsLsRequest{Path: "/workspace/repo"})
		a.expect(404, "GET", "/session/"+id+"/", nil)
		if _, ok := a.m.lastSeen(id); ok {
			t.Fatalf("%s: a 404 left an activity entry", name)
		}
	}
	if n := len(a.m.activity); n != 0 {
		t.Fatalf("%d activity entries for unknown ids", n)
	}
}

func TestCreateSpecPruneDirs(t *testing.T) {
	cfg := testConfig()
	cfg.FsPruneDirs = []string{".git", "dist"}
	m, f := newTestManager(t, cfg)
	_, cid := create(t, m, api.StartSessionRequest{})
	if got := f.container(cid).spec.PruneDirs; !slices.Equal(got, cfg.FsPruneDirs) {
		t.Fatalf("PruneDirs = %q, want %q", got, cfg.FsPruneDirs)
	}
}
