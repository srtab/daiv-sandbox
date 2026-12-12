package agent

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

const pPID = 1

// RunReaper must be the process's only wait4 caller (no exec.Cmd.Wait elsewhere): it reaps every
// child, routing statuses of started commands by pid and dropping orphans'.
func (e *Execs) RunReaper(ctx context.Context) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGCHLD)
	defer signal.Stop(sigs)
	e.mu.Lock()
	e.reaping = true
	e.mu.Unlock()
	defer e.stopReaping()
	for {
		e.reapExited()
		select {
		case <-ctx.Done():
			return
		case <-sigs:
		}
	}
}

func (e *Execs) reapExited() {
	for {
		e.mu.Lock()
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if x := e.byPid[pid]; x != nil {
			e.reapedLocked(x, ws)
		}
		e.mu.Unlock()
		if pid <= 0 || err != nil {
			return
		}
	}
}

func (e *Execs) stopReaping() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reaping = false
	for _, x := range e.byPid {
		go e.waitOne(x)
	}
}

// waitOne waits for x to exit without reaping it, then reaps under e.mu, so a pid Kill
// signals as a process group is never one the kernel has already released.
func (e *Execs) waitOne(x *execution) {
	var info [128]byte
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(x.pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		e.mu.Lock()
		if x.reaped {
			e.mu.Unlock()
			return
		}
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(x.pid, &ws, syscall.WNOHANG, nil)
		switch {
		case pid == x.pid:
			e.reapedLocked(x, ws)
		case err != nil:
			// Reaped by a waiter outside this Execs, so the real status is lost.
			e.reapedLocked(x, syscall.WaitStatus(255<<8))
		default:
			e.mu.Unlock()
			continue
		}
		e.mu.Unlock()
		return
	}
}
