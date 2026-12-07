package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

func newExecs(t *testing.T) *Execs {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	return NewExecs(os.Environ(), root)
}

func startExec(t *testing.T, e *Execs, cmd, workdir string, timeout time.Duration, env map[string]string) string {
	t.Helper()
	id, err := e.Start(cmd, workdir, timeout, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Kill(id, false) })
	return id
}

func waitExited(t *testing.T, e *Execs, id string) api.ExecStatus {
	t.Helper()
	st, err := e.Get(id, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "exited" {
		t.Fatalf("state %q after 30s, output %q", st.State, st.Output)
	}
	if st.ExitCode == nil {
		t.Fatal("exited without an exit code")
	}
	return st
}

func runExec(t *testing.T, e *Execs, cmd string, timeout time.Duration) api.ExecStatus {
	t.Helper()
	return waitExited(t, e, startExec(t, e, cmd, "", timeout, nil))
}

func readPids(path string) []int {
	b, _ := os.ReadFile(path)
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		if p, err := strconv.Atoi(f); err == nil {
			pids = append(pids, p)
		}
	}
	return pids
}

func TestExecOutputAndExit(t *testing.T) {
	st := runExec(t, newExecs(t), "echo a; echo b >&2; exit 3", 0)
	if !strings.Contains(st.Output, "a\n") || !strings.Contains(st.Output, "b\n") {
		t.Fatalf("output %q", st.Output)
	}
	eq(t, *st.ExitCode, 3)
	eq(t, st.TimedOut, false)
}

func TestExecPipefail(t *testing.T) {
	eq(t, *runExec(t, newExecs(t), "false | true", 0).ExitCode, 1)
}

func TestExecTimeoutKillsTree(t *testing.T) {
	setBackstopSlack(t, 0)
	e := newExecs(t)
	pidFile := filepath.Join(t.TempDir(), "pids")
	t.Cleanup(func() {
		for _, p := range readPids(pidFile) {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	})
	script := fmt.Sprintf(`p='%s'
sleep 300 & echo $! >> "$p"
setsid sleep 300 & echo $! >> "$p"
(sh -c 'sleep 300 & echo $! >> "$1"' -- "$p")
echo done-start
sleep 300`, pidFile)
	st := runExec(t, e, script, time.Second)
	eq(t, *st.ExitCode, 124)
	eq(t, st.TimedOut, true)
	if !strings.Contains(st.Output, "done-start") ||
		!strings.HasSuffix(st.Output, "\nCommand timed out after 1s and was killed.") {
		t.Fatalf("output %q", st.Output)
	}
	pids := readPids(pidFile)
	if len(pids) != 3 {
		t.Fatalf("pids %v", pids)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, p := range pids {
		for !errors.Is(syscall.Kill(p, 0), syscall.ESRCH) {
			if time.Now().After(deadline) {
				t.Fatalf("pid %d still alive 5s after the timeout", p)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func TestExecInvalidUTF8(t *testing.T) {
	eq(t, runExec(t, newExecs(t), `printf '\377ok'`, 0).Output, "�ok")
}

func TestExecOutputCap(t *testing.T) {
	st := runExec(t, newExecs(t), `head -c 20000000 /dev/zero | tr '\0' a`, 0)
	eq(t, *st.ExitCode, 0)
	if len(st.Output) > OutputCap+200 {
		t.Fatalf("output is %d bytes", len(st.Output))
	}
	nl := strings.LastIndex(st.Output, "\n")
	if nl != OutputCap || !strings.HasPrefix(st.Output[nl+1:], "[output truncated:") {
		t.Fatalf("last newline at %d, tail %q", nl, st.Output[max(0, nl-10):])
	}
	if strings.Trim(st.Output[:nl], "a") != "" {
		t.Fatal("kept output is not the command's first bytes")
	}
}

func TestGetWaitsThenReturns(t *testing.T) {
	e := newExecs(t)
	id := startExec(t, e, "sleep 0.3; echo x", "", 0, nil)
	st, err := e.Get(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, st.State, "running")
	if st.ExitCode != nil {
		t.Fatalf("running exec has exit code %d", *st.ExitCode)
	}
	st, err = e.Get(id, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, st.State, "exited")
	eq(t, st.Output, "x\n")
	eq(t, *st.ExitCode, 0)
	eq(t, st.ExecID, id)
}

func TestRetention(t *testing.T) {
	e := newExecs(t)
	ids := make([]string, 70)
	for i := range ids {
		ids[i] = startExec(t, e, "true", "", 0, nil)
		waitExited(t, e, ids[i])
	}
	for i, id := range ids {
		_, err := e.Get(id, 0)
		if i < 6 && !errors.Is(err, ErrUnknownExec) {
			t.Fatalf("exec %d: err %v, want ErrUnknownExec", i, err)
		}
		if i >= 6 && err != nil {
			t.Fatalf("exec %d: %v", i, err)
		}
	}
	if err := e.Kill(ids[0], false); !errors.Is(err, ErrUnknownExec) {
		t.Fatalf("kill evicted: %v", err)
	}
	if _, err := e.Get("nope", 0); !errors.Is(err, ErrUnknownExec) {
		t.Fatalf("get unknown: %v", err)
	}
}

func TestExecNoShell(t *testing.T) {
	e := newExecs(t)
	e.Shell = "/nonexistent/sh"
	st := waitExited(t, e, startExec(t, e, "echo hi", "", 0, nil))
	eq(t, *st.ExitCode, 127)
	if !strings.Contains(st.Output, "/nonexistent/sh") {
		t.Fatalf("output %q", st.Output)
	}
}

func TestExecWorkdirAndEnv(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "repo", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := NewExecs(append(os.Environ(), "FOO=base", "KEEP=k"), root)
	id := startExec(t, e, `pwd; echo "$FOO $KEEP $BAR $DAIV_AGENT_EXEC_ID"`, "", 0,
		map[string]string{"FOO": "req", "BAR": "b"})
	eq(t, waitExited(t, e, id).Output, filepath.Join(root, "repo")+"\nreq k b "+id+"\n")
	for workdir, want := range map[string]string{"sub": "repo/sub", "/workspace": "", "/workspace/repo/sub": "repo/sub"} {
		st := waitExited(t, e, startExec(t, e, "pwd", workdir, 0, nil))
		eq(t, st.Output, filepath.Join(root, want)+"\n")
	}
	st := waitExited(t, e, startExec(t, e, "pwd", "/workspace/missing", 0, nil))
	eq(t, *st.ExitCode, 126)
	if !strings.Contains(st.Output, "/workspace/missing") {
		t.Fatalf("output %q", st.Output)
	}
	if _, err := e.Start("echo", "", 0, map[string]string{"A=B": "x"}); err == nil {
		t.Fatal("env key with '=' accepted")
	}
}

func TestKillRunning(t *testing.T) {
	e := newExecs(t)
	id := startExec(t, e, "echo started; sleep 300", "", 0, nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := e.Get(id, 0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(st.Output, "started") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command never printed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := e.Kill(id, false); err != nil {
		t.Fatal(err)
	}
	st, err := e.Get(id, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, st.State, "exited")
	eq(t, *st.ExitCode, 128+int(syscall.SIGTERM))
	eq(t, st.TimedOut, false)
}

func TestReaperRoutesExitsAndReapsOrphans(t *testing.T) {
	setSubreaper := func(on uintptr) {
		const prSetChildSubreaper = 36
		if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, on, 0); errno != 0 {
			t.Fatal(errno)
		}
	}
	setSubreaper(1)
	t.Cleanup(func() { setSubreaper(0) })
	e := newExecs(t)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		e.RunReaper(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	for {
		e.mu.Lock()
		reaping := e.reaping
		e.mu.Unlock()
		if reaping {
			break
		}
		time.Sleep(time.Millisecond)
	}
	pidFile := filepath.Join(t.TempDir(), "orphan")
	st := runExec(t, e, fmt.Sprintf(`sh -c 'sleep 0.2 >/dev/null 2>&1 & echo $! > "$1"' -- '%s'; exit 5`, pidFile), 0)
	eq(t, *st.ExitCode, 5)
	orphans := readPids(pidFile)
	if len(orphans) != 1 {
		t.Fatalf("orphan pids %v", orphans)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !errors.Is(syscall.Kill(orphans[0], 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			t.Fatalf("orphan %d was not reaped", orphans[0])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func setBackstopSlack(t *testing.T, d time.Duration) {
	t.Helper()
	old := backstopSlack
	backstopSlack = d
	t.Cleanup(func() { backstopSlack = old })
}

func TestKillTimedOutRendersTimeout(t *testing.T) {
	e := newExecs(t)
	id := startExec(t, e, "sleep 30", "", 2*time.Second, nil)
	if err := e.Kill(id, true); err != nil {
		t.Fatal(err)
	}
	st := waitExited(t, e, id)
	eq(t, *st.ExitCode, 124)
	eq(t, st.TimedOut, true)
	if !strings.HasSuffix(st.Output, "Command timed out after 2s and was killed.") {
		t.Fatalf("output %q", st.Output)
	}
}

func TestBackstopFiresAfterSlack(t *testing.T) {
	setBackstopSlack(t, 300*time.Millisecond)
	e := newExecs(t)
	start := time.Now()
	st := runExec(t, e, "sleep 30", time.Second)
	eq(t, *st.ExitCode, 124)
	if time.Since(start) < 1300*time.Millisecond {
		t.Fatalf("backstop fired after %v", time.Since(start))
	}
}

func TestPlainKillIsNotTimedOut(t *testing.T) {
	e := newExecs(t)
	id := startExec(t, e, "sleep 30", "", 0, nil)
	if err := e.Kill(id, false); err != nil {
		t.Fatal(err)
	}
	st := waitExited(t, e, id)
	eq(t, *st.ExitCode, 143)
	eq(t, st.TimedOut, false)
}

func TestHugeTimeoutDoesNotFireAtOnce(t *testing.T) {
	e := newExecs(t)
	id := startExec(t, e, "true", "", wire.Seconds(math.MaxInt), nil)
	st := waitExited(t, e, id)
	eq(t, *st.ExitCode, 0)
	eq(t, st.TimedOut, false)
}
