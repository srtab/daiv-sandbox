package node

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/driver"
	"github.com/srtab/daiv-sandbox/poc/internal/egress"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
	"github.com/srtab/daiv-sandbox/poc/internal/sessionid"
)

type logRecord struct {
	level           slog.Level
	msg             string
	session, reason string
}

type logRecorder struct {
	mu      sync.Mutex
	records []logRecord
}

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logRecorder) WithGroup(string) slog.Handler            { return l }

func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	rec := logRecord{level: r.Level, msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case obs.SessionKey:
			rec.session = a.Value.String()
		case "reason":
			rec.reason = a.Value.String()
		}
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, rec)
	return nil
}

func (l *logRecorder) reaper(level slog.Level) []logRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logRecord
	for _, r := range l.records {
		if r.level == level && strings.HasPrefix(r.msg, "reaper:") {
			out = append(out, r)
		}
	}
	return out
}

type reapRig struct {
	t        *testing.T
	m        *Manager
	f        *fakeDriver
	clock    *testClock
	logs     *logRecorder
	ctx      context.Context
	storeDir string
}

func newReapRig(t *testing.T) *reapRig {
	t.Helper()
	cfg := testConfig()
	cfg.SessionGrace, cfg.MaxStopped, cfg.RunningMaxIdle = 6*time.Hour, 2, 4*time.Hour
	storeDir := t.TempDir()
	store, err := egress.OpenStore(filepath.Join(storeDir, "egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeDriver(t)
	m := NewManager(cfg, f, store, nil)
	clock := &testClock{t: time.Now()}
	m.now = clock.Now
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &reapRig{t: t, m: m, f: f, clock: clock, logs: logs, ctx: testCtx(t), storeDir: storeDir}
}

func (r *reapRig) sandbox(node string) (id, cid string) {
	r.t.Helper()
	cid, err := r.f.Create(r.ctx, driver.SandboxSpec{Node: node})
	if err != nil {
		r.t.Fatal(err)
	}
	return sessionid.Format(node, cid), cid
}

// stopped is a node-a sandbox that finished ago before the clock; 0 leaves its finish time unknown.
func (r *reapRig) stopped(ago time.Duration) (id, cid string) {
	id, cid = r.sandbox("node-a")
	if ago > 0 {
		r.f.setFinished(cid, r.clock.Now().Add(-ago))
	}
	return id, cid
}

func (r *reapRig) started() (id, cid string) {
	r.t.Helper()
	id, cid = r.sandbox("node-a")
	if err := r.f.Start(r.ctx, cid); err != nil {
		r.t.Fatal(err)
	}
	return id, cid
}

func (r *reapRig) running(seenAgo time.Duration) (id, cid string) {
	id, cid = r.started()
	r.m.adopt(id)
	r.m.mu.Lock()
	r.m.activity[id] = r.clock.Now().Add(-seenAgo)
	r.m.mu.Unlock()
	return id, cid
}

func (r *reapRig) browser(node, sessionID string) string {
	r.t.Helper()
	bid, err := r.f.CreateBrowser(r.ctx, driver.BrowserSpec{Image: "browser:test", Node: node, SessionID: sessionID})
	if err != nil {
		r.t.Fatal(err)
	}
	return bid
}

func (r *reapRig) policy(id string) {
	r.t.Helper()
	if err := r.m.store.Set(id, *allowAll()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *reapRig) hasPolicy(id string) bool {
	_, ok := r.m.store.Get(id)
	return ok
}

func (r *reapRig) hasVolume(name string) bool {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	_, ok := r.f.volumes[name]
	return ok
}

func (r *reapRig) gone(cid string) bool { return r.f.container(cid) == nil }

func (r *reapRig) reap(want ReapResult) {
	r.t.Helper()
	if got := r.m.Reap(r.ctx); got != want {
		r.t.Fatalf("Reap = %+v, want %+v", got, want)
	}
}

// underLock runs fn once, when the reaper inspects cid while it holds the session's lock.
func (r *reapRig) underLock(id, cid string, fn func()) {
	var once sync.Once
	r.f.set(func(f *fakeDriver) {
		f.beforeInspect = func(got string) {
			if got != cid {
				return
			}
			if release, err := r.m.locks.Acquire(r.ctx, id, 0); err == nil {
				release()
				return
			}
			once.Do(fn)
		}
	})
}

func (r *reapRig) wantSkipped(id string) {
	r.t.Helper()
	r.wantNoErrors()
	for _, rec := range r.logs.reaper(slog.LevelInfo) {
		if rec.session == id && strings.Contains(rec.msg, "skipped") {
			return
		}
	}
	r.t.Fatalf("no Info line for skipping %s: %+v", id, r.logs.reaper(slog.LevelInfo))
}

func (r *reapRig) wantNoErrors() {
	r.t.Helper()
	if errs := r.logs.reaper(slog.LevelError); len(errs) > 0 {
		r.t.Fatalf("reaper logged errors: %+v", errs)
	}
}

func TestReapRemovesStoppedPastGrace(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.stopped(7 * time.Hour)
	ws := r.f.container(cid).workspace
	r.policy(id)
	r.reap(ReapResult{Stopped: 1})
	if !r.gone(cid) || r.hasVolume(ws) || r.hasPolicy(id) {
		t.Fatalf("kept: sandbox %v, workspace %v, policy %v", !r.gone(cid), r.hasVolume(ws), r.hasPolicy(id))
	}
	infos := r.logs.reaper(slog.LevelInfo)
	if len(infos) != 1 || infos[0].msg != "reaper: removed" || infos[0].session != id {
		t.Fatalf("Info lines = %+v", infos)
	}
	r.wantNoErrors()
}

func TestReapKeepsStoppedWithinGrace(t *testing.T) {
	r := newReapRig(t)
	_, cid := r.stopped(5 * time.Hour)
	r.reap(ReapResult{})
	if r.gone(cid) {
		t.Fatal("a stopped sandbox within grace was removed")
	}
}

func TestReapKeepsUnknownFinishTime(t *testing.T) {
	r := newReapRig(t)
	r.m.cfg.MaxStopped = 1
	_, unknown := r.stopped(0)
	_, hour := r.stopped(time.Hour)
	r.reap(ReapResult{Capped: 1})
	if r.gone(unknown) || !r.gone(hour) {
		t.Fatalf("unknown removed %v, 1 h one removed %v; want false, true", r.gone(unknown), r.gone(hour))
	}
}

func TestReapCapRemovesOldestFirst(t *testing.T) {
	r := newReapRig(t)
	var cids []string
	for h := 1; h <= 4; h++ {
		_, cid := r.stopped(time.Duration(h) * time.Hour)
		cids = append(cids, cid)
	}
	r.reap(ReapResult{Capped: 2})
	for i, cid := range cids {
		if want := i >= 2; r.gone(cid) != want {
			t.Errorf("finished %d h ago: removed %v, want %v", i+1, r.gone(cid), want)
		}
	}
}

func TestReapCapZeroRemovesAllStopped(t *testing.T) {
	r := newReapRig(t)
	r.m.cfg.MaxStopped = 0
	_, hour := r.stopped(time.Hour)
	_, unknown := r.stopped(0)
	_, live := r.running(0)
	r.reap(ReapResult{Capped: 2})
	if !r.gone(hour) || !r.gone(unknown) || r.gone(live) {
		t.Fatalf("removed: 1 h %v, unknown %v, running %v", r.gone(hour), r.gone(unknown), r.gone(live))
	}
}

func TestReapRemovesIdleRunning(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.running(5 * time.Hour)
	r.reap(ReapResult{Idle: 1})
	if !r.gone(cid) {
		t.Fatal("an idle running sandbox was kept")
	}
	if _, ok := r.m.lastSeen(id); ok {
		t.Fatal("the removed session kept its activity")
	}
}

func TestReapKeepsRecentlyActive(t *testing.T) {
	r := newReapRig(t)
	_, cid := r.running(3 * time.Hour)
	r.reap(ReapResult{})
	if r.gone(cid) {
		t.Fatal("a recently active sandbox was removed")
	}
}

func TestReapIdleDisabled(t *testing.T) {
	r := newReapRig(t)
	r.m.cfg.RunningMaxIdle = 0
	_, cid := r.running(5 * time.Hour)
	r.reap(ReapResult{})
	if r.gone(cid) {
		t.Fatal("removed for idleness with the idle sweep disabled")
	}
}

func TestReapSeedsUnknownActivity(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.started()
	r.reap(ReapResult{})
	if r.gone(cid) {
		t.Fatal("a running sandbox with unknown activity was removed")
	}
	wantSeen(t, r.m, id, r.clock.Now())
	r.clock.Advance(5 * time.Hour)
	r.reap(ReapResult{Idle: 1})
	if !r.gone(cid) {
		t.Fatal("the seeded sandbox was kept once idle")
	}
}

func TestReapKeepsSessionWithTunnel(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.running(5 * time.Hour)
	r.m.trackTunnel(id, func() {})
	r.reap(ReapResult{})
	if r.gone(cid) {
		t.Fatal("a session with an open tunnel was removed")
	}
}

func TestReapSkipsBusySession(t *testing.T) {
	r := newReapRig(t)
	stoppedID, stoppedCID := r.stopped(7 * time.Hour)
	idleID, idleCID := r.running(5 * time.Hour)
	var releases []func()
	for _, id := range []string{stoppedID, idleID} {
		release, err := r.m.locks.Acquire(r.ctx, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	r.reap(ReapResult{})
	if r.gone(stoppedCID) || r.gone(idleCID) {
		t.Fatal("a busy session was removed")
	}
	r.wantNoErrors()
	for _, release := range releases {
		release()
	}
	r.reap(ReapResult{Stopped: 1, Idle: 1})
}

func TestReapSkipsSandboxWarmedUnderLock(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.stopped(7 * time.Hour)
	r.underLock(id, cid, func() {
		if err := r.f.Start(r.ctx, cid); err != nil {
			t.Error(err)
		}
	})
	r.reap(ReapResult{})
	if c := r.f.container(cid); c == nil || !c.running {
		t.Fatal("the sandbox warmed under the lock was removed")
	}
	r.wantSkipped(id)
}

func TestReapSkipsSandboxStoppedAgainUnderLock(t *testing.T) {
	for name, tc := range map[string]struct {
		cap      int
		finished []time.Duration // the first is the sandbox the step picks
	}{
		"past grace":   {cap: 2, finished: []time.Duration{7 * time.Hour}},
		"over the cap": {cap: 1, finished: []time.Duration{3 * time.Hour, time.Hour}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReapRig(t)
			r.m.cfg.MaxStopped = tc.cap
			var cids []string
			for _, ago := range tc.finished {
				_, cid := r.stopped(ago)
				cids = append(cids, cid)
			}
			id := sessionid.Format("node-a", cids[0])
			r.underLock(id, cids[0], func() {
				if err := r.f.Start(r.ctx, cids[0]); err != nil {
					t.Error(err)
				}
				if err := r.f.Stop(r.ctx, cids[0], 0); err != nil {
					t.Error(err)
				}
			})
			r.reap(ReapResult{})
			for _, cid := range cids {
				if r.gone(cid) {
					t.Fatalf("%s removed, though the sandbox picked was stopped again with a new finish time", cid)
				}
			}
			r.wantSkipped(id)
		})
	}
}

func TestReapSkipsSessionActiveUnderLock(t *testing.T) {
	for name, activate := range map[string]func(m *Manager, id string){
		"touched": func(m *Manager, id string) { m.touch(id) },
		"tunnel":  func(m *Manager, id string) { m.trackTunnel(id, func() {}) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newReapRig(t)
			id, cid := r.running(5 * time.Hour)
			r.underLock(id, cid, func() { activate(r.m, id) })
			r.reap(ReapResult{})
			if r.gone(cid) {
				t.Fatal("a session that became active under the lock was removed")
			}
			r.wantSkipped(id)
		})
	}
}

func TestReapCountsSandboxGoneUnderLock(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.stopped(7 * time.Hour)
	r.m.adopt(id)
	r.underLock(id, cid, func() {
		if err := r.f.Remove(r.ctx, cid, true); err != nil {
			t.Error(err)
		}
	})
	r.reap(ReapResult{Stopped: 1})
	if _, ok := r.m.lastSeen(id); ok {
		t.Fatal("a session gone under the lock kept its activity")
	}
	infos := r.logs.reaper(slog.LevelInfo)
	if len(infos) != 1 || infos[0].msg != "reaper: removed" || infos[0].session != id ||
		!strings.Contains(infos[0].reason, "already gone") {
		t.Fatalf("Info lines = %+v", infos)
	}
	r.wantNoErrors()
}

func TestReapListingFailureEndsSweep(t *testing.T) {
	for _, listing := range []string{"ListBrowsers", "ListWorkspaces", "List"} {
		t.Run(listing, func(t *testing.T) {
			r := newReapRig(t)
			_, stoppedCID := r.stopped(7 * time.Hour)
			orphan := sessionid.Format("node-a", randomContainerID())
			r.browser("node-a", orphan)
			r.policy(orphan)
			r.m.adopt(orphan)
			r.f.addVolume("daiv-poc-ws-orphan", r.clock.Now().Add(-7*time.Hour))
			r.f.set(func(f *fakeDriver) { f.listErr = map[string]error{listing: errors.New("injected listing failure")} })
			r.reap(ReapResult{})
			_, seen := r.m.lastSeen(orphan)
			if r.gone(stoppedCID) || r.f.browserOf(orphan) == nil || !r.hasPolicy(orphan) ||
				!r.hasVolume("daiv-poc-ws-orphan") || !seen {
				t.Fatalf("removed after a failed listing: sandbox %v, browser %v, policy %v, volume %v, activity %v",
					r.gone(stoppedCID), r.f.browserOf(orphan) == nil, !r.hasPolicy(orphan),
					!r.hasVolume("daiv-poc-ws-orphan"), !seen)
			}
			if errs := r.logs.reaper(slog.LevelError); len(errs) != 1 {
				t.Fatalf("Error lines = %+v, want one", errs)
			}
		})
	}
}

func TestReapCountsSandboxWhosePolicyDeleteFailed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	r := newReapRig(t)
	id, cid := r.stopped(7 * time.Hour)
	r.policy(id)
	if err := os.Chmod(r.storeDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.storeDir, 0o700) })
	r.reap(ReapResult{Stopped: 1})
	if !r.gone(cid) || !r.hasPolicy(id) {
		t.Fatalf("sandbox removed %v, policy kept %v; want true, true", r.gone(cid), r.hasPolicy(id))
	}
	errs := r.logs.reaper(slog.LevelError)
	if len(errs) != 1 || errs[0].session != id || !strings.Contains(errs[0].msg, "egress policy") {
		t.Fatalf("Error lines = %+v, want one naming the egress policy", errs)
	}
	if err := os.Chmod(r.storeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	r.reap(ReapResult{Policies: 1})
}

func TestReapRemovesOrphanBrowser(t *testing.T) {
	r := newReapRig(t)
	liveID, _ := r.stopped(0)
	orphanID, orphanCID := r.stopped(0)
	r.browser("node-a", liveID)
	r.browser("node-a", orphanID)
	if err := r.f.Remove(r.ctx, orphanCID, true); err != nil {
		t.Fatal(err)
	}
	r.reap(ReapResult{Browsers: 1})
	if r.f.browserOf(orphanID) != nil || r.f.browserOf(liveID) == nil {
		t.Fatalf("orphan kept %v, live browser removed %v", r.f.browserOf(orphanID) != nil, r.f.browserOf(liveID) == nil)
	}
}

func TestReapRemovesOldOrphanVolume(t *testing.T) {
	r := newReapRig(t)
	_, cid := r.stopped(0)
	used := r.f.container(cid).workspace
	old := r.clock.Now().Add(-7 * time.Hour)
	r.f.addVolume(used, old)
	r.f.addVolume("daiv-poc-ws-orphan", old)
	r.reap(ReapResult{Volumes: 1})
	if r.hasVolume("daiv-poc-ws-orphan") || !r.hasVolume(used) {
		t.Fatalf("orphan kept %v, used workspace removed %v", r.hasVolume("daiv-poc-ws-orphan"), !r.hasVolume(used))
	}
}

func TestReapKeepsYoungOrphanVolume(t *testing.T) {
	r := newReapRig(t)
	r.f.addVolume("daiv-poc-ws-young", r.clock.Now().Add(-time.Hour))
	r.reap(ReapResult{})
	if !r.hasVolume("daiv-poc-ws-young") {
		t.Fatal("a young orphan volume was removed")
	}
}

func TestReapKeepsOrphanVolumeWithUnknownCreatedAt(t *testing.T) {
	r := newReapRig(t)
	r.f.addVolume("daiv-poc-ws-unknown", time.Time{})
	r.reap(ReapResult{})
	if !r.hasVolume("daiv-poc-ws-unknown") {
		t.Fatal("an orphan volume with an unknown creation time was removed")
	}
}

func TestReapRemovesOrphanPolicy(t *testing.T) {
	r := newReapRig(t)
	liveID, _ := r.stopped(0)
	orphanID := sessionid.Format("node-a", randomContainerID())
	r.policy(liveID)
	r.policy(orphanID)
	r.reap(ReapResult{Policies: 1})
	if r.hasPolicy(orphanID) || !r.hasPolicy(liveID) {
		t.Fatalf("orphan kept %v, live policy deleted %v", r.hasPolicy(orphanID), !r.hasPolicy(liveID))
	}
}

// createDuringList makes the next List miss a session created right after its snapshot, as a racing Create would.
func (r *reapRig) createDuringList(create func(id string)) *string {
	created := new(string)
	r.f.set(func(f *fakeDriver) {
		f.afterList = func() {
			*created, _ = r.stopped(0)
			create(*created)
		}
	})
	return created
}

func TestReapPolicySnapshotBeforeList(t *testing.T) {
	r := newReapRig(t)
	id := r.createDuringList(r.policy)
	r.reap(ReapResult{})
	if !r.hasPolicy(*id) {
		t.Fatal("the policy of a session created during the sweep was deleted")
	}
}

func TestReapActivitySnapshotBeforeList(t *testing.T) {
	r := newReapRig(t)
	id := r.createDuringList(r.m.adopt)
	r.reap(ReapResult{})
	if _, ok := r.m.lastSeen(*id); !ok {
		t.Fatal("the activity of a session created during the sweep was forgotten")
	}
}

func TestReapForgetsActivityOfUnlistedSession(t *testing.T) {
	r := newReapRig(t)
	id := sessionid.Format("node-a", randomContainerID())
	r.m.adopt(id)
	r.reap(ReapResult{})
	if _, ok := r.m.lastSeen(id); ok {
		t.Fatal("the activity of a session with no sandbox survived the sweep")
	}
}

func TestReapRemovesBrowserWithSandbox(t *testing.T) {
	r := newReapRig(t)
	id, cid := r.stopped(7 * time.Hour)
	r.browser("node-a", id)
	r.reap(ReapResult{Stopped: 1})
	if !r.gone(cid) || r.f.browserOf(id) != nil {
		t.Fatalf("sandbox kept %v, browser kept %v", !r.gone(cid), r.f.browserOf(id) != nil)
	}
}

func TestReapOnlyThisNode(t *testing.T) {
	r := newReapRig(t)
	_, otherCID := r.sandbox("node-b")
	r.f.setFinished(otherCID, r.clock.Now().Add(-7*time.Hour))
	otherSession := sessionid.Format("node-b", randomContainerID())
	r.browser("node-b", otherSession)
	r.policy(otherSession)
	r.reap(ReapResult{})
	if r.gone(otherCID) || r.f.browserOf(otherSession) == nil || !r.hasPolicy(otherSession) {
		t.Fatalf("node-b removed: sandbox %v, browser %v, policy %v",
			r.gone(otherCID), r.f.browserOf(otherSession) == nil, !r.hasPolicy(otherSession))
	}
}

func TestReapContinuesAfterFailure(t *testing.T) {
	r := newReapRig(t)
	failID, failCID := r.stopped(7 * time.Hour)
	_, okCID := r.stopped(8 * time.Hour)
	r.f.set(func(f *fakeDriver) { f.removeErr = map[string]error{failCID: errors.New("injected remove failure")} })
	r.reap(ReapResult{Stopped: 1})
	if r.gone(failCID) || !r.gone(okCID) {
		t.Fatalf("failing one removed %v, other removed %v; want false, true", r.gone(failCID), r.gone(okCID))
	}
	errs := r.logs.reaper(slog.LevelError)
	if len(errs) != 1 || errs[0].session != failID {
		t.Fatalf("Error lines = %+v, want one for %s", errs, failID)
	}
}
