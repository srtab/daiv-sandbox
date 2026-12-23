package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
)

// ReapResult counts what each step of a sweep removed.
type ReapResult struct{ Stopped, Capped, Idle, Browsers, Engines, Volumes, Policies int }

// sweep is one sweep's view of the node. Policies, activity, browsers and engines are read before the
// sandboxes: each is created only once its sandbox exists, so a session created meanwhile keeps them.
type sweep struct {
	policies, known  []string
	browsers         []driver.BrowserRef
	engines          []driver.EngineRef
	workspaces       []driver.Workspace
	live, used       map[string]bool
	running, stopped []string
}

type stoppedSandbox struct {
	id                string
	finished, created time.Time
}

// RunReaper sweeps every ReaperInterval, the first one an interval after the call, until ctx ends.
// A sweep that panics is logged and the loop goes on.
func (m *Manager) RunReaper(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.ReaperInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		var r ReapResult
		sweepOnce := func() error { r = m.sweepFn(ctx); return nil }
		if err := obs.Safe("reaper sweep", sweepOnce); err != nil || ctx.Err() != nil {
			continue
		}
		logSweep(r)
	}
}

func logSweep(r ReapResult) {
	if r == (ReapResult{}) {
		slog.Debug("reaper: sweep removed nothing")
		return
	}
	slog.Info("reaper: sweep done", "stopped", r.Stopped, "capped", r.Capped, "idle", r.Idle,
		"browsers", r.Browsers, "engines", r.Engines, "volumes", r.Volumes, "policies", r.Policies)
}

// reapFailed logs a failed step as an Error, or as Debug once ctx is done: a sweep cut short by
// shutdown is no incident.
func reapFailed(ctx context.Context, msg string, args ...any) {
	level := slog.LevelError
	if ctx.Err() != nil {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, msg, args...)
}

// Reap sweeps this node once; a failed listing ends the sweep, a failed removal only skips that item.
func (m *Manager) Reap(ctx context.Context) ReapResult {
	now := m.now()
	s, err := m.survey(ctx)
	if err != nil {
		reapFailed(ctx, "reaper: listing failed; sweep skipped", "error", err)
		return ReapResult{}
	}
	var r ReapResult
	var kept []stoppedSandbox
	r.Stopped, kept = m.reapPastGrace(ctx, now, m.finishTimes(ctx, s.stopped))
	r.Capped = m.reapOverCap(ctx, kept)
	r.Idle = m.reapIdle(ctx, now, s.running)
	r.Browsers = m.reapOrphanBrowsers(ctx, s)
	r.Engines = m.reapOrphanEngines(ctx, s) // before the volumes: an engine mounts its session's workspace
	r.Volumes = m.reapOrphanVolumes(ctx, now, s)
	r.Policies = m.reapOrphanPolicies(s)
	for _, id := range s.known {
		if !s.live[id] {
			m.forgetActivity(id)
		}
	}
	return r
}

func (m *Manager) survey(ctx context.Context) (s sweep, err error) {
	if m.store != nil {
		s.policies = m.store.IDs()
	}
	m.mu.Lock()
	s.known = slices.Collect(maps.Keys(m.activity))
	m.mu.Unlock()
	if s.browsers, err = m.d.ListBrowsers(ctx, m.cfg.Node); err != nil {
		return s, fmt.Errorf("browsers: %w", err)
	}
	if s.engines, err = m.d.ListEngines(ctx, m.cfg.Node); err != nil {
		return s, fmt.Errorf("engines: %w", err)
	}
	if s.workspaces, err = m.d.ListWorkspaces(ctx, m.cfg.Node); err != nil {
		return s, fmt.Errorf("workspaces: %w", err)
	}
	sandboxes, err := m.d.List(ctx, m.cfg.Node)
	if err != nil {
		return s, fmt.Errorf("sandboxes: %w", err)
	}
	s.live, s.used = map[string]bool{}, map[string]bool{}
	for _, st := range sandboxes {
		id := sessionid.Format(m.cfg.Node, st.ID)
		s.live[id], s.used[st.Workspace] = true, true
		if st.Running {
			s.running = append(s.running, id)
		} else {
			s.stopped = append(s.stopped, id)
		}
	}
	return s, nil
}

// finishTimes inspects each stopped sandbox, as only Inspect reports when it finished.
func (m *Manager) finishTimes(ctx context.Context, ids []string) []stoppedSandbox {
	out := make([]stoppedSandbox, 0, len(ids))
	for _, id := range ids {
		st, err := m.state(ctx, id)
		switch {
		case errors.Is(err, ErrSessionNotFound):
		case err != nil:
			reapFailed(ctx, "reaper: inspecting the sandbox failed", obs.SessionKey, id, "error", err)
		case !st.Running:
			out = append(out, stoppedSandbox{id, st.FinishedAt, st.Created})
		}
	}
	return out
}

// reapPastGrace leaves a sandbox that never started and is younger than the grace, as one still being
// created is; it takes no part in the cap either.
func (m *Manager) reapPastGrace(
	ctx context.Context, now time.Time, stopped []stoppedSandbox,
) (n int, kept []stoppedSandbox) {
	for _, s := range stopped {
		switch {
		case s.finished.IsZero() && (s.created.IsZero() || now.Sub(s.created) < m.cfg.SessionGrace):
		case s.finished.IsZero() || now.Sub(s.finished) < m.cfg.SessionGrace:
			kept = append(kept, s)
		case m.removeGuarded(ctx, s.id, "stopped past grace", stoppedAt(s.finished)):
			n++
		}
	}
	return n, kept
}

// reapOverCap counts an unknown finish time as newest, so such a sandbox goes last.
func (m *Manager) reapOverCap(ctx context.Context, stopped []stoppedSandbox) (n int) {
	slices.SortStableFunc(stopped, func(a, b stoppedSandbox) int {
		if a.finished.IsZero() != b.finished.IsZero() {
			if a.finished.IsZero() {
				return 1
			}
			return -1
		}
		return a.finished.Compare(b.finished)
	})
	for _, s := range stopped[:max(0, len(stopped)-m.cfg.MaxStopped)] {
		if m.removeGuarded(ctx, s.id, "stopped over the cap", stoppedAt(s.finished)) {
			n++
		}
	}
	return n
}

// reapIdle counts a running session with no known activity, as after a node restart, as active from now.
func (m *Manager) reapIdle(ctx context.Context, now time.Time, running []string) (n int) {
	if m.cfg.RunningMaxIdle <= 0 {
		return 0
	}
	for _, id := range running {
		if _, ok := m.lastSeen(id); !ok {
			m.adopt(id)
			slog.Debug("reaper: no activity known for a running session; counting from now", obs.SessionKey, id)
			continue
		}
		stillIdle := func(st driver.State) bool { return st.Running && m.idle(id, now) }
		if m.idle(id, now) && m.removeGuarded(ctx, id, "idle", stillIdle) {
			n++
		}
	}
	return n
}

func (m *Manager) idle(id string, now time.Time) bool {
	last, ok := m.lastSeen(id)
	return ok && !m.hasTunnels(id) && now.Sub(last) >= m.cfg.RunningMaxIdle
}

func (m *Manager) reapOrphanBrowsers(ctx context.Context, s sweep) (n int) {
	for _, b := range s.browsers {
		if s.live[b.SessionID] {
			continue
		}
		m.forget(browserKey(b.SessionID))
		if err := m.d.RemoveBrowser(ctx, b.ID); err != nil && !errors.Is(err, driver.ErrNotFound) {
			reapFailed(ctx, "reaper: removing an orphan browser failed", obs.SessionKey, b.SessionID, "error", err)
			continue
		}
		slog.Info("reaper: removed", obs.SessionKey, b.SessionID, "reason", "orphan browser")
		n++
	}
	return n
}

func (m *Manager) reapOrphanEngines(ctx context.Context, s sweep) (n int) {
	for _, e := range s.engines {
		if s.live[e.SessionID] {
			continue
		}
		m.forget(engineKey(e.SessionID))
		if err := m.d.RemoveEngine(ctx, e.ID); err != nil && !errors.Is(err, driver.ErrNotFound) {
			reapFailed(ctx, "reaper: removing an orphan engine failed", obs.SessionKey, e.SessionID, "error", err)
			continue
		}
		slog.Info("reaper: removed", obs.SessionKey, e.SessionID, "reason", "orphan engine")
		n++
	}
	return n
}

// reapOrphanVolumes leaves a young volume, which may belong to a sandbox still being created.
func (m *Manager) reapOrphanVolumes(ctx context.Context, now time.Time, s sweep) (n int) {
	for _, w := range s.workspaces {
		if s.used[w.Name] || w.CreatedAt.IsZero() || now.Sub(w.CreatedAt) < m.cfg.SessionGrace {
			continue
		}
		if err := m.d.RemoveWorkspace(ctx, w.Name); err != nil {
			reapFailed(ctx, "reaper: removing an orphan workspace failed", "volume", w.Name, "error", err)
			continue
		}
		slog.Info("reaper: removed", "volume", w.Name, "reason", "orphan workspace")
		n++
	}
	return n
}

func (m *Manager) reapOrphanPolicies(s sweep) (n int) {
	for _, id := range s.policies {
		if _, err := m.resolve(id); err != nil || s.live[id] {
			continue
		}
		if err := m.store.Delete(id); err != nil {
			slog.Error("reaper: deleting an orphan egress policy failed", obs.SessionKey, id, "error", err)
			continue
		}
		slog.Info("reaper: removed", obs.SessionKey, id, "reason", "orphan egress policy")
		n++
	}
	return n
}

// stoppedAt pins a stopped sandbox's removal to the finish time it was decided on: one warmed and
// stopped again since then finished later, and is no longer the one the step chose.
func stoppedAt(finished time.Time) func(driver.State) bool {
	return func(st driver.State) bool { return !st.Running && st.FinishedAt.Equal(finished) }
}

// removeGuarded removes a session, with its browser, only if check still holds under the session's
// lock; the lock is taken without waiting, so a busy session is left to the next sweep.
func (m *Manager) removeGuarded(ctx context.Context, id, reason string, check func(driver.State) bool) bool {
	release, err := m.locks.Acquire(ctx, id, 0)
	switch {
	case err != nil && ctx.Err() != nil:
		slog.Debug("reaper: sweep cancelled; skipped", obs.SessionKey, id, "reason", reason)
		return false
	case err != nil:
		slog.Debug("reaper: session busy; skipped", obs.SessionKey, id, "reason", reason, "error", err)
		return false
	}
	defer release()
	st, err := m.state(ctx, id)
	switch {
	case errors.Is(err, ErrSessionNotFound):
		return m.reaped(id, reason+", already gone")
	case err != nil:
		reapFailed(ctx, "reaper: inspecting the sandbox failed", obs.SessionKey, id, "reason", reason, "error", err)
		return false
	case !check(st):
		slog.Info("reaper: the session changed before its lock was taken; skipped", obs.SessionKey, id, "reason", reason)
		return false
	}
	if _, err := m.StopBrowser(ctx, id, true); err != nil {
		reapFailed(ctx, "reaper: removing the browser failed", obs.SessionKey, id, "reason", reason, "error", err)
	}
	switch err := m.Remove(ctx, id); {
	case errors.Is(err, ErrSessionNotFound):
		reason += ", already gone"
	case errors.Is(err, errPolicyKept):
		reapFailed(ctx, "reaper: removed the sandbox, but deleting its egress policy failed",
			obs.SessionKey, id, "reason", reason, "error", err)
	case err != nil:
		reapFailed(ctx, "reaper: removing the sandbox failed", obs.SessionKey, id, "reason", reason, "error", err)
		return false
	}
	return m.reaped(id, reason)
}

func (m *Manager) reaped(id, reason string) bool {
	m.forgetActivity(id)
	slog.Info("reaper: removed", obs.SessionKey, id, "reason", reason)
	return true
}

func (m *Manager) state(ctx context.Context, id string) (driver.State, error) {
	cid, err := m.resolve(id)
	if err != nil {
		return driver.State{}, err
	}
	return m.inspect(ctx, cid)
}
