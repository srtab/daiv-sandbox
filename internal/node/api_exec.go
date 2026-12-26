package node

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	runWorkdir      = "/workspace/repo"
	pollWaitSeconds = 60
	minPollInterval = time.Second
	killTimeout     = 5 * time.Second
	stateExited     = "exited"
)

// commandEnv mirrors sessions.py _get_exec_environment: a writable HOME/XDG base, egress keys winning.
func (h *handler) commandEnv(id string) map[string]string {
	env := map[string]string{
		"HOME":            sandboxHome,
		"XDG_CACHE_HOME":  sandboxHome + "/.cache",
		"XDG_CONFIG_HOME": sandboxHome + "/.config",
		"XDG_STATE_HOME":  sandboxHome + "/.local/state",
		"XDG_DATA_HOME":   sandboxHome + "/.local/share",
	}
	maps.Copy(env, h.m.ExecEnv(id))
	return env
}

// 0 means no timeout.
func (h *handler) timeoutSeconds(req *int) int {
	if req != nil {
		return *req
	}
	return int(h.cfg.CommandTimeout / time.Second)
}

func (h *handler) run(w http.ResponseWriter, r *http.Request) {
	var req api.RunRequest
	err := decodeBody(w, r, &req, "commands")
	if err == nil && req.Timeout != nil && *req.Timeout < 0 {
		err = atLeast("timeout", 0)
	}
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		timeout := h.timeoutSeconds(req.Timeout)
		if timeout > 0 {
			// The commands share one grace, or each could overrun in turn.
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, h.m.overrunAt(wire.Seconds(timeout), len(req.Commands)))
			defer cancel()
		}
		results := []api.RunResult{}
		for _, cmd := range req.Commands {
			res, err := h.runCommand(ctx, id, cmd, timeout)
			if err != nil {
				return err
			}
			results = append(results, res)
			if res.TimedOut || req.FailFast && res.ExitCode != 0 {
				break
			}
		}
		writeJSON(w, http.StatusOK, api.RunResponse{Results: results})
		return nil
	})
}

func (h *handler) startExec(ctx context.Context, id, cmd string, timeout int) (string, error) {
	args := wire.ExecStartArgs{Command: cmd, Workdir: runWorkdir, TimeoutSeconds: timeout, Env: h.commandEnv(id)}
	return h.m.StartExec(ctx, id, args)
}

// runCommand kills the command when it cannot see it finish, so nothing runs on without the lock.
func (h *handler) runCommand(ctx context.Context, id, cmd string, timeout int) (api.RunResult, error) {
	execID, err := h.startExec(ctx, id, cmd, timeout)
	if err != nil {
		return api.RunResult{}, err
	}
	st, err := h.waitExited(ctx, id, execID)
	if err != nil {
		h.kill(ctx, id, execID)
		return api.RunResult{}, err
	}
	return api.RunResult{Command: cmd, Output: st.Output, ExitCode: *st.ExitCode, TimedOut: st.TimedOut}, nil
}

// waitExited polls in bounded waits: the manager caps every call, so one unbounded wait would cut
// long commands short.
func (h *handler) waitExited(ctx context.Context, id, execID string) (api.ExecStatus, error) {
	for {
		var st api.ExecStatus
		polled := time.Now()
		err := h.m.Call(ctx, id, wire.OpExecGet, wire.ExecGetArgs{ExecID: execID, WaitSeconds: pollWaitSeconds}, &st)
		switch {
		case remoteCode(err) == wire.CodeUnknownExec:
			return st, unavailable(err)
		case err != nil:
			return st, err
		case st.State == stateExited && st.ExitCode == nil:
			return st, errors.New("node: agent reported an exit without an exit code")
		case st.State == stateExited:
			return st, nil
		}
		if time.Since(polled) < minPollInterval {
			// The next poll reports ctx's end: only the manager stops a sandbox that overran.
			_ = sleep(ctx, minPollInterval)
		}
	}
}

func (h *handler) kill(ctx context.Context, id, execID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer cancel()
	if err := h.m.Call(ctx, id, wire.OpExecKill, wire.ExecKillArgs{ExecID: execID}, nil); err != nil {
		slog.Warn("killing exec failed", obs.SessionKey, id, "exec", execID, "error", err)
	}
}

func (h *handler) execStart(w http.ResponseWriter, r *http.Request) {
	var req api.ExecStartRequest
	err := decodeBody(w, r, &req, "command")
	if err == nil && req.Timeout != nil && *req.Timeout < 0 {
		err = atLeast("timeout", 0)
	}
	if err != nil {
		h.fail(w, r, "", "", err)
		return
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		execID, err := h.startExec(ctx, id, req.Command, h.timeoutSeconds(req.Timeout))
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, api.ExecStartResponse{ExecID: execID})
		return nil
	})
}

func (h *handler) execGet(w http.ResponseWriter, r *http.Request) {
	wait := 0
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			h.fail(w, r, "", "", invalid("int_parsing", "Input should be a non-negative integer", "query", "wait"))
			return
		}
		wait = n
	}
	h.session(w, r, true, workspaceNotFound, func(ctx context.Context, id string) error {
		var st api.ExecStatus
		err := h.m.Call(ctx, id, wire.OpExecGet, wire.ExecGetArgs{ExecID: r.PathValue("exec_id"), WaitSeconds: wait}, &st)
		if remoteCode(err) == wire.CodeUnknownExec {
			return detailError(http.StatusNotFound, "Exec not found")
		}
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, st)
		return nil
	})
}
