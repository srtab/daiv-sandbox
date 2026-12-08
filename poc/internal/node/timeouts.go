package node

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const timeoutKillWait = 30 * time.Second

// StartExec starts the command and, with a timeout, kills it from the host clock: the agent's own
// timers run on the sandbox clock, which gVisor warps.
func (m *Manager) StartExec(ctx context.Context, id string, args wire.ExecStartArgs) (string, error) {
	var started api.ExecStartResponse
	if err := m.Call(ctx, id, wire.OpExecStart, args, &started); err != nil {
		return "", err
	}
	if args.TimeoutSeconds > 0 {
		m.armTimeout(id, started.ExecID, wire.Seconds(args.TimeoutSeconds))
	}
	return started.ExecID, nil
}

func (m *Manager) armTimeout(id, execID string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := time.AfterFunc(d, func() { _ = obs.Safe("exec timeout kill", func() error { return m.fireTimeout(id, execID) }) })
	if m.timers[id] == nil {
		m.timers[id] = map[string]*time.Timer{}
	}
	m.timers[id][execID] = t
}

func (m *Manager) fireTimeout(id, execID string) error {
	m.mu.Lock()
	if byExec := m.timers[id]; byExec != nil {
		delete(byExec, execID)
		if len(byExec) == 0 {
			delete(m.timers, id)
		}
	}
	m.mu.Unlock()
	return m.timeoutKill(id, execID)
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

func (m *Manager) dropTimers(id string) {
	m.mu.Lock()
	byExec := m.timers[id]
	delete(m.timers, id)
	m.mu.Unlock()
	for _, t := range byExec {
		t.Stop()
	}
}
