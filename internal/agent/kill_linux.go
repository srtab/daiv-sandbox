package agent

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	killGrace      = 3 * time.Second
	killStep       = 200 * time.Millisecond
	killRounds     = 5
	killGraceTicks = int(killGrace / killStep)
)

//nolint:gocritic // a warped clock only changes how long the grace before SIGKILL is
func (e *Execs) killTree(x *execution) error {
	marker := []byte(ExecMarkerEnv + "=" + x.id)
	sweep := func(sig syscall.Signal) (left bool) {
		e.mu.Lock()
		group := !x.reaped && x.pid > 0
		if group {
			_ = syscall.Kill(-x.pid, sig)
		}
		e.mu.Unlock()
		pids := markedTree(marker)
		for _, p := range pids {
			_ = syscall.Kill(p, sig)
		}
		return group || len(pids) > 0
	}
	if !sweep(syscall.SIGTERM) {
		return nil
	}
	for range killGraceTicks {
		time.Sleep(killStep)
		if !sweep(0) {
			return nil
		}
	}
	for range killRounds {
		sweep(syscall.SIGKILL)
		time.Sleep(killStep)
		if !sweep(0) {
			return nil
		}
	}
	return fmt.Errorf("exec %s: processes survived SIGKILL", x.id)
}

// markedTree lists live processes carrying marker in their environment, plus every member of a process
// group or session one of them leads (catches children that replaced their environment).
func markedTree(marker []byte) []int {
	self := os.Getpid()
	ents, _ := os.ReadDir("/proc")
	var pids []int
	marked := map[int]bool{}
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil || pid <= 1 || pid == self {
			continue
		}
		pids = append(pids, pid)
		if env, err := os.ReadFile("/proc/" + d.Name() + "/environ"); err == nil && hasEnvEntry(env, marker) {
			marked[pid] = true
		}
	}
	if len(marked) == 0 {
		return nil
	}
	var out []int
	for _, pid := range pids {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			continue
		}
		state, pgrp, sid, ok := parseStat(b)
		if ok && state != 'Z' && (marked[pid] || marked[pgrp] || marked[sid]) {
			out = append(out, pid)
		}
	}
	return out
}

func hasEnvEntry(environ, entry []byte) bool {
	for len(environ) > 0 {
		var kv []byte
		kv, environ, _ = bytes.Cut(environ, []byte{0})
		if bytes.Equal(kv, entry) {
			return true
		}
	}
	return false
}

func parseStat(b []byte) (state byte, pgrp, sid int, ok bool) {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, 0, 0, false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 4 || f[0] == "" {
		return 0, 0, 0, false
	}
	pgrp, err1 := strconv.Atoi(f[2])
	sid, err2 := strconv.Atoi(f[3])
	return f[0][0], pgrp, sid, err1 == nil && err2 == nil
}
