package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	OutputCap     = 16 << 20
	ExecMarkerEnv = "DAIV_AGENT_EXEC_ID"

	pipefailWrapper = `if [ -x /bin/bash ]; then exec /bin/bash -o pipefail -c "$1"; else exec /bin/sh -o pipefail -c "$1"; fi`
	defaultWorkdir  = LogicalRoot + "/repo"
	exitTimedOut    = 124
	retainFinished  = 64
	drainAfterExit  = 3 * time.Second

	stateRunning = "running"
	stateExited  = "exited"
)

var backstopSlack = 60 * time.Second

var ErrUnknownExec = errors.New("unknown exec")

type Execs struct {
	Shell string

	baseEnv  []string
	workRoot string

	mu       sync.Mutex
	execs    map[string]*execution
	byPid    map[int]*execution
	finished []string
	reaping  bool
}

type execution struct {
	id       string
	pid      int
	timeout  time.Duration
	pipe     *os.File
	timer    *time.Timer
	raw      []byte
	total    int64
	reaped   bool
	outDone  bool
	exited   bool
	timedOut bool
	exitCode int
	output   string
	done     chan struct{}
}

func NewExecs(baseEnv []string, workRoot string) *Execs {
	return &Execs{
		Shell:    "/bin/sh",
		baseEnv:  baseEnv,
		workRoot: workRoot,
		execs:    map[string]*execution{},
		byPid:    map[int]*execution{},
	}
}

func (e *Execs) Start(cmd, workdir string, timeout time.Duration, env map[string]string) (string, error) {
	if err := validateStart(cmd, workdir, env); err != nil {
		return "", err
	}
	id, err := newExecID()
	if err != nil {
		return "", err
	}
	x := &execution{id: id, timeout: timeout, done: make(chan struct{})}
	logical, dir := e.resolveWorkdir(workdir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		reason := error(syscall.ENOTDIR)
		if err != nil {
			reason = cause(err)
		}
		e.failStart(x, 126, fmt.Sprintf("daiv-agent: cannot use workdir %s: %v\n", logical, reason))
		return id, nil
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return "", err
	}
	defer stdin.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer w.Close()

	e.mu.Lock()
	defer e.mu.Unlock()
	proc, err := os.StartProcess(e.Shell, []string{e.Shell, "-c", pipefailWrapper, "--", cmd}, &os.ProcAttr{
		Dir:   dir,
		Env:   mergeEnv(e.baseEnv, env, ExecMarkerEnv+"="+id),
		Files: []*os.File{stdin, w, w},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		r.Close()
		code := 126
		if errors.Is(err, syscall.ENOENT) {
			code = 127
		}
		e.finishFailedLocked(x, code, fmt.Sprintf("daiv-agent: cannot run %s: %v\n", e.Shell, cause(err)))
		return id, nil
	}
	x.pid = proc.Pid
	_ = proc.Release()
	x.pipe = r
	e.execs[id] = x
	e.byPid[x.pid] = x
	if !e.reaping {
		go e.waitOne(x)
	}
	if timeout > 0 {
		x.timer = time.AfterFunc(addSaturating(timeout, backstopSlack), func() { _ = e.expire(x) }) //nolint:gocritic // a backstop: the node times commands
	}
	go e.collect(x)
	return id, nil
}

func (e *Execs) Get(id string, wait time.Duration) (api.ExecStatus, error) {
	e.mu.Lock()
	x := e.execs[id]
	e.mu.Unlock()
	if x == nil {
		return api.ExecStatus{}, ErrUnknownExec
	}
	if wait > 0 {
		t := time.NewTimer(wait) //nolint:gocritic // the node polls again when this ends early
		select {
		case <-x.done:
		case <-t.C:
		}
		t.Stop()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	st := api.ExecStatus{ExecID: x.id, State: stateRunning, TimedOut: x.timedOut}
	if x.exited {
		code := x.exitCode
		st.State, st.Output, st.ExitCode = stateExited, x.output, &code
	} else {
		st.Output = renderOutput(x.raw, x.total, false, 0)
	}
	return st, nil
}

func (e *Execs) Kill(id string, timedOut bool) error {
	e.mu.Lock()
	x := e.execs[id]
	e.mu.Unlock()
	if x == nil {
		return ErrUnknownExec
	}
	if timedOut {
		return e.expire(x)
	}
	return e.killTree(x)
}

func (e *Execs) expire(x *execution) error {
	e.mu.Lock()
	if x.exited {
		e.mu.Unlock()
		return nil
	}
	x.timedOut = true
	e.mu.Unlock()
	return e.killTree(x)
}

func addSaturating(a, b time.Duration) time.Duration {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func (e *Execs) collect(x *execution) {
	buf := make([]byte, 64<<10)
	for {
		n, err := x.pipe.Read(buf)
		if n > 0 {
			e.mu.Lock()
			keep := min(n, OutputCap-len(x.raw))
			x.raw = append(x.raw, buf[:keep]...)
			x.total += int64(n)
			e.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	e.mu.Lock()
	x.outDone = true
	e.maybeFinishLocked(x)
	e.mu.Unlock()
	x.pipe.Close()
}

func (e *Execs) reapedLocked(x *execution, ws syscall.WaitStatus) {
	x.reaped = true
	delete(e.byPid, x.pid)
	x.exitCode = ws.ExitStatus()
	if ws.Signaled() {
		x.exitCode = 128 + int(ws.Signal())
	}
	if !x.outDone {
		_ = x.pipe.SetReadDeadline(time.Now().Add(drainAfterExit)) //nolint:gocritic // short, and only after the exit
	}
	e.maybeFinishLocked(x)
}

func (e *Execs) maybeFinishLocked(x *execution) {
	if x.exited || !x.reaped || !x.outDone {
		return
	}
	if x.timer != nil {
		x.timer.Stop()
	}
	if x.timedOut {
		x.exitCode = exitTimedOut
	}
	x.output = renderOutput(x.raw, x.total, x.timedOut, x.timeout)
	x.raw = nil
	x.exited = true
	e.retainLocked(x)
	close(x.done)
}

func (e *Execs) failStart(x *execution, code int, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishFailedLocked(x, code, msg)
}

func (e *Execs) finishFailedLocked(x *execution, code int, msg string) {
	x.reaped, x.outDone, x.exited = true, true, true
	x.exitCode, x.output = code, msg
	e.execs[x.id] = x
	e.retainLocked(x)
	close(x.done)
}

func (e *Execs) retainLocked(x *execution) {
	e.finished = append(e.finished, x.id)
	if len(e.finished) > retainFinished {
		delete(e.execs, e.finished[0])
		e.finished = e.finished[1:]
	}
}

func renderOutput(raw []byte, total int64, timedOut bool, timeout time.Duration) string {
	out := sanitize(string(raw))
	truncated := total > int64(len(raw))
	if len(out) > OutputCap {
		cut := OutputCap
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out, truncated = out[:cut], true
	}
	if truncated {
		out = lineBreak(out) + fmt.Sprintf("[output truncated: the command wrote %d bytes, the cap is %d]", total, OutputCap)
	}
	if timedOut {
		out = lineBreak(out) + fmt.Sprintf("Command timed out after %.0fs and was killed.", timeout.Seconds())
	}
	return out
}

func lineBreak(s string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		return s + "\n"
	}
	return s
}

func (e *Execs) resolveWorkdir(workdir string) (logical, real string) {
	logical = workdir
	switch {
	case workdir == "":
		logical = defaultWorkdir
	case !strings.HasPrefix(workdir, "/"):
		logical = defaultWorkdir + "/" + workdir
	}
	if logical == LogicalRoot || strings.HasPrefix(logical, LogicalRoot+"/") {
		return logical, filepath.Join(e.workRoot, strings.TrimPrefix(logical, LogicalRoot))
	}
	return logical, logical
}

func validateStart(cmd, workdir string, env map[string]string) error {
	if strings.ContainsRune(cmd, 0) || strings.ContainsRune(workdir, 0) {
		return &wire.RemoteError{Code: wire.CodeBadRequest, Message: "command and workdir must not contain NUL"}
	}
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid environment variable %q", k)
		}
	}
	return nil
}

func mergeEnv(base []string, extra map[string]string, marker string) []string {
	out := make([]string, 0, len(base)+len(extra)+1)
	at := make(map[string]int, cap(out))
	set := func(kv string) {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := at[k]; ok {
			out[i] = kv
			return
		}
		at[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range base {
		set(kv)
	}
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		set(k + "=" + extra[k])
	}
	set(marker)
	return out
}

func cause(err error) error {
	if u := errors.Unwrap(err); u != nil {
		return u
	}
	return err
}

func newExecID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
