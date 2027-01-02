package node

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	timeoutKillWait = 30 * time.Second
	// defaultExecGrace outlasts the agent's own backstop, which kills a command 60s after its timeout.
	defaultExecGrace = 90 * time.Second
)

var errAgentFailed = errors.New("node: the agent does not hold to a command's timeout, so its sandbox was stopped")

// execTimeout holds the agent to a command's timeout on the host clock. It is kept until a caller sees
// the command end: an agent may tell checkOverrun that it did and the caller that it runs on.
type execTimeout struct {
	overrun     time.Time
	kill, check *time.Timer
	stop        func()
}

// StartExec starts the command and, with a timeout, kills it from the host clock: the agent's own
// timers run on the sandbox clock, which gVisor warps.
func (m *Manager) StartExec(ctx context.Context, id string, args wire.ExecStartArgs) (string, error) {
	timeout, limit := wire.Seconds(args.TimeoutSeconds), callTimeout
	overrun := m.overrunAt(timeout, 1)
	if timeout > 0 {
		limit = m.execGrace
	}
	if d, ok := ctx.Deadline(); ok && d.Before(overrun) {
		overrun = d
	}
	startCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var started api.ExecStartResponse
	err := m.Call(startCtx, id, wire.OpExecStart, args, &started)
	// A reused id would let the end of one command lift the limit of another.
	reused := err == nil && m.timeoutOf(id, started.ExecID) != nil
	switch {
	case reused, timeout > 0 && silent(err):
		m.stopOverrun(id, started.ExecID)
		return "", unavailable(errAgentFailed)
	case err != nil:
		return "", err
	case timeout > 0:
		m.armTimeout(id, started.ExecID, timeout, overrun)
	}
	return started.ExecID, nil
}

// overrunAt adds the n timeouts one by one: their product can overflow a Duration.
func (m *Manager) overrunAt(timeout time.Duration, n int) time.Time {
	at := time.Now().Add(m.execGrace)
	for range n {
		at = at.Add(timeout)
	}
	return at
}

func (m *Manager) armTimeout(id, execID string, timeout time.Duration, overrun time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.timers[id] == nil {
		m.timers[id] = map[string]*execTimeout{}
	}
	m.timers[id][execID] = &execTimeout{
		overrun: overrun,
		kill: time.AfterFunc(timeout, func() {
			_ = obs.Safe("exec timeout kill", func() error { return m.timeoutKill(id, execID) })
		}),
		check: time.AfterFunc(time.Until(overrun), func() {
			_ = obs.Safe("exec overrun check", func() error { m.checkOverrun(id, execID); return nil })
		}),
		stop: sync.OnceFunc(func() { m.stopOverrun(id, execID) }),
	}
}

// timeoutKill takes no session lock: a run holding it is waiting on this very command.
func (m *Manager) timeoutKill(id, execID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeoutKillWait)
	defer cancel()
	err := m.Call(ctx, id, wire.OpExecKill, wire.ExecKillArgs{ExecID: execID, TimedOut: true}, nil)
	var re *wire.RemoteError
	if err == nil || errors.Is(err, ErrSessionNotFound) || errors.As(err, &re) && re.Code == wire.CodeUnknownExec {
		return nil
	}
	slog.Error("timeout kill failed", obs.SessionKey, id, "exec", execID, "error", err)
	return err
}

// checkOverrun stops the sandbox unless its agent says the command ended. Like timeoutKill it takes no
// session lock, and it leaves alone a sandbox stopped meanwhile, whose timers are gone.
func (m *Manager) checkOverrun(id, execID string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeoutKillWait)
	defer cancel()
	var st api.ExecStatus
	err := m.fetchExec(ctx, id, wire.ExecGetArgs{ExecID: execID}, &st)
	if ended(st, err) || errors.Is(err, ErrSessionNotFound) {
		return
	}
	if t := m.timeoutOf(id, execID); t != nil {
		t.stop()
	}
}

// stopOverrun goes through Docker, as the agent has failed; when Docker fails too, it is tried again.
func (m *Manager) stopOverrun(id, execID string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout+2*m.cfg.StopTimeout)
	defer cancel()
	slog.Warn("the agent does not hold to a command's timeout; stopping its sandbox", obs.SessionKey, id, "exec", execID)
	if err := m.Stop(ctx, id); err != nil && !errors.Is(err, ErrSessionNotFound) {
		slog.Error("stopping the sandbox of a failed agent failed", obs.SessionKey, id, "exec", execID, "error", err)
		m.forgetExec(id, execID)
		m.armTimeout(id, execID, 0, time.Now().Add(m.execGrace))
	}
}

func ended(st api.ExecStatus, err error) bool {
	return err == nil && st.State == stateExited || remoteCode(err) == wire.CodeUnknownExec
}

// silent reports whether the agent let a call's deadline pass, as opposed to Docker failing.
func silent(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, driver.ErrUnavailable)
}

func (m *Manager) timeoutOf(id, execID string) *execTimeout {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.timers[id][execID]
}

func (m *Manager) forgetExec(id, execID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.timers[id][execID]
	if t == nil {
		return
	}
	t.kill.Stop()
	t.check.Stop()
	delete(m.timers[id], execID)
	if len(m.timers[id]) == 0 {
		delete(m.timers, id)
	}
}

func (m *Manager) dropTimers(id string) {
	m.mu.Lock()
	byExec := m.timers[id]
	delete(m.timers, id)
	m.mu.Unlock()
	for _, t := range byExec {
		t.kill.Stop()
		t.check.Stop()
	}
}
