package node

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

// forged answers an exec op in the agent's place; false leaves the call without an answer.
type forged func(op wire.Op, get wire.ExecGetArgs) (reply any, ok bool)

// takeOver replaces the sandbox's agent, as code in the sandbox can do.
func takeOver(f *fakeDriver, cid string, answer forged) {
	f.set(func(f *fakeDriver) {
		f.containers[cid].hostile = func(c net.Conn) {
			sess, err := wire.ServerSession(c)
			if err != nil {
				return
			}
			defer sess.Close()
			for {
				st, err := sess.AcceptStream()
				if err != nil {
					return
				}
				go func() {
					defer st.Close()
					var req wire.Request
					var get wire.ExecGetArgs
					if err := wire.ReadMsg(st, &req); err != nil {
						return
					}
					_ = json.Unmarshal(req.Args, &get)
					reply, ok := answer(req.Op, get)
					switch {
					case !ok:
						<-sess.CloseChan()
					case req.Op == wire.OpExecGet:
						_ = wire.ReplyWithBody(st, reply, strings.NewReader(""))
					default:
						_ = wire.Reply(st, reply, nil)
					}
				}()
			}
		}
	})
	f.drop(cid)
}

// obliging starts nothing, agrees to every kill and answers exec.get with get.
func obliging(get func(wire.ExecGetArgs) api.ExecStatus) forged {
	return func(op wire.Op, args wire.ExecGetArgs) (any, bool) {
		switch op {
		case wire.OpExecStart:
			return api.ExecStartResponse{ExecID: "forged"}, true
		case wire.OpExecGet:
			return get(args), true
		default:
			return struct{}{}, true
		}
	}
}

func silentOn(op wire.Op, next forged) forged {
	return func(got wire.Op, args wire.ExecGetArgs) (any, bool) {
		if got == op {
			return nil, false
		}
		return next(got, args)
	}
}

func forgedRunning(wire.ExecGetArgs) api.ExecStatus {
	return api.ExecStatus{ExecID: "forged", State: "running"}
}

func forgedExit(wire.ExecGetArgs) api.ExecStatus {
	code := 0
	return api.ExecStatus{ExecID: "forged", State: "exited", ExitCode: &code}
}

func overrunRig(t *testing.T, grace time.Duration) (a *apiRig, id, cid string) {
	t.Helper()
	m, f := newTestManager(t, testConfig())
	m.execGrace = grace
	a = serveAPI(t, m, f)
	id = a.createSession(api.StartSessionRequest{})
	return a, id, a.cid(id)
}

func (a *apiRig) isRunning(cid string) bool {
	return a.f.read(func(f *fakeDriver) int {
		if f.containers[cid].running {
			return 1
		}
		return 0
	}) == 1
}

func (a *apiRig) waitStopped(cid string, limit time.Duration) {
	a.t.Helper()
	for deadline := time.Now().Add(limit); a.isRunning(cid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			a.t.Fatalf("the sandbox still runs after %v", limit)
		}
	}
}

func TestRunStopsSandboxWhoseAgentOverruns(t *testing.T) {
	var starts atomic.Int32
	for name, answer := range map[string]forged{
		"reports running":      obliging(forgedRunning),
		"silent on exec.get":   silentOn(wire.OpExecGet, obliging(forgedRunning)),
		"silent on exec.start": silentOn(wire.OpExecStart, obliging(forgedRunning)),
		"silent on the second exec.start": func(op wire.Op, args wire.ExecGetArgs) (any, bool) {
			if op == wire.OpExecStart {
				if starts.Add(1) == 2 {
					return nil, false
				}
			}
			return obliging(forgedExit)(op, args)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, id, cid := overrunRig(t, 300*time.Millisecond)
			takeOver(a.f, cid, answer)
			one := 1
			start := time.Now()
			a.expect(http.StatusServiceUnavailable, "POST", "/session/"+id+"/", api.RunRequest{Commands: []string{"a", "b"}, Timeout: &one})
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("the run held the session for %v", d)
			}
			a.waitStopped(cid, 2*time.Second)
			if res := a.run(id, api.RunRequest{Commands: []string{"echo ok"}, Timeout: &one}); res[0].Output != "ok\n" {
				t.Fatalf("run after the stop = %+v", res)
			}
			a.expect(http.StatusNoContent, "DELETE", "/session/"+id+"/?force=true", nil)
		})
	}
}

func TestRunCommandsShareOneGrace(t *testing.T) {
	a, id, cid := overrunRig(t, time.Second)
	takeOver(a.f, cid, obliging(func(args wire.ExecGetArgs) api.ExecStatus {
		time.Sleep(1700 * time.Millisecond)
		return forgedExit(args)
	}))
	one := 1
	start := time.Now()
	a.expect(http.StatusServiceUnavailable, "POST", "/session/"+id+"/", api.RunRequest{Commands: []string{"a", "b", "c"}, Timeout: &one})
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the run held the session for %v", d)
	}
	a.waitStopped(cid, 2*time.Second)
}

func TestExecOverrunStopsSandboxUnpolled(t *testing.T) {
	for name, answer := range map[string]forged{
		"reports running":    obliging(forgedRunning),
		"silent on the kill": silentOn(wire.OpExecKill, obliging(forgedRunning)),
	} {
		t.Run(name, func(t *testing.T) {
			a, id, cid := overrunRig(t, 300*time.Millisecond)
			takeOver(a.f, cid, answer)
			execID := timeoutExec(t, a, id, "a", 1)
			a.waitStopped(cid, 5*time.Second)
			a.expect(http.StatusNotFound, "GET", "/session/"+id+"/exec/"+execID, nil)
		})
	}
}

func TestExecOverrunStopsTheEngineToo(t *testing.T) {
	m, f := newTestManager(t, withEngine(testConfig()))
	m.execGrace = 300 * time.Millisecond
	a := serveAPI(t, m, f)
	id := a.createSession(api.StartSessionRequest{Docker: true})
	takeOver(f, a.cid(id), obliging(forgedRunning))
	timeoutExec(t, a, id, "a", 1)
	a.waitStopped(a.cid(id), 5*time.Second)
	if a.isRunning(f.engineOf(id).id) {
		t.Fatal("the sandbox was stopped but its engine still runs")
	}
}

func TestExecOverrunStopRetriedWhenDockerFails(t *testing.T) {
	a, id, cid := overrunRig(t, 300*time.Millisecond)
	a.f.set(func(f *fakeDriver) { f.stopErrs = 1 })
	takeOver(a.f, cid, obliging(forgedRunning))
	timeoutExec(t, a, id, "a", 1)
	a.waitStopped(cid, 5*time.Second)
}

func TestExecGetStopsSandboxOfSilentAgent(t *testing.T) {
	a, id, cid := overrunRig(t, 300*time.Millisecond)
	takeOver(a.f, cid, silentOn(wire.OpExecGet, obliging(forgedRunning)))
	execID := timeoutExec(t, a, id, "a", 600)
	start := time.Now()
	a.expect(http.StatusServiceUnavailable, "GET", "/session/"+id+"/exec/"+execID, nil)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the poll held the session for %v", d)
	}
	if a.isRunning(cid) {
		t.Fatal("the sandbox still runs")
	}
}

func TestExecReportedRunningPastItsLimit(t *testing.T) {
	a, id, cid := overrunRig(t, 300*time.Millisecond)
	const pollWait = 1
	takeOver(a.f, cid, obliging(func(args wire.ExecGetArgs) api.ExecStatus {
		if args.WaitSeconds == pollWait {
			return forgedRunning(args)
		}
		return forgedExit(args)
	}))
	execID := timeoutExec(t, a, id, "a", 1)
	time.Sleep(2 * time.Second)
	if !a.isRunning(cid) {
		t.Fatal("the sandbox was stopped although its agent reported the exit")
	}
	a.expect(http.StatusServiceUnavailable, "GET", "/session/"+id+"/exec/"+execID+"?wait=1", nil)
	if a.isRunning(cid) {
		t.Fatal("the sandbox still runs")
	}
}

func TestReusedExecIDStopsSandbox(t *testing.T) {
	for name, timeout := range map[string]int{"with a timeout": 600, "without": 0} {
		t.Run(name, func(t *testing.T) {
			a, id, cid := overrunRig(t, defaultExecGrace)
			takeOver(a.f, cid, obliging(forgedExit))
			timeoutExec(t, a, id, "a", 600)
			a.expect(http.StatusServiceUnavailable, "POST", "/session/"+id+"/", api.RunRequest{Commands: []string{"b"}, Timeout: &timeout})
			if a.isRunning(cid) {
				t.Fatal("the sandbox still runs")
			}
		})
	}
}

func TestTimedOutExecKeepsSandbox(t *testing.T) {
	a, id, cid := overrunRig(t, time.Second)
	execID := timeoutExec(t, a, id, "sleep 30", 1)
	time.Sleep(3 * time.Second)
	if !a.isRunning(cid) {
		t.Fatal("the sandbox was stopped although the command was killed in time")
	}
	st := decode[api.ExecStatus](t, a.expect(http.StatusOK, "GET", "/session/"+id+"/exec/"+execID, nil))
	if st.State != "exited" || !st.TimedOut || *st.ExitCode != 124 {
		t.Fatalf("exec %+v", st)
	}
	if a.m.timeoutOf(id, execID) != nil {
		t.Fatal("the limit is still kept after the caller saw the exit")
	}
}
