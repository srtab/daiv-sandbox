package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

func newAgent(t *testing.T) *Agent {
	t.Helper()
	run, err := os.MkdirTemp("", "a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	root := t.TempDir()
	for _, d := range []string{"repo", "repos", "skills", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return New(Config{SocketDir: filepath.Join(run, "run"), WorkspaceRoot: root, EgressListen: "127.0.0.1:0"})
}

func startAgent(t *testing.T, a *Agent) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	select {
	case <-a.ready:
	case err := <-done:
		t.Fatalf("Run returned before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("agent not ready after 5s")
	}
}

func clientOn(t *testing.T, c net.Conn) *yamux.Session {
	t.Helper()
	s, err := wire.ClientSession(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func pipeAttach(t *testing.T, a *Agent) *yamux.Session {
	t.Helper()
	node, agentEnd := net.Pipe()
	go func() { _ = a.ServeAttach(agentEnd) }()
	return clientOn(t, node)
}

func dialAttach(t *testing.T, a *Agent) *yamux.Session {
	t.Helper()
	c, err := net.Dial("unix", filepath.Join(a.cfg.SocketDir, SocketName))
	if err != nil {
		t.Fatal(err)
	}
	return clientOn(t, c)
}

func procAttach(t *testing.T, a *Agent) (*yamux.Session, <-chan error) {
	t.Helper()
	node, stdio := net.Pipe()
	exited := make(chan error, 1)
	go func() { exited <- Attach(a.cfg.SocketDir, stdio, stdio) }()
	return clientOn(t, node), exited
}

func ctx10s(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func call(t *testing.T, s *yamux.Session, op wire.Op, args, out any) error {
	t.Helper()
	return wire.Call(ctx10s(t), s, op, args, out)
}

func ping(t *testing.T, s *yamux.Session) {
	t.Helper()
	var res wire.PingResult
	if err := call(t, s, wire.OpPing, nil, &res); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if res.PID != os.Getpid() {
		t.Fatalf("ping pid %d, want %d", res.PID, os.Getpid())
	}
}

func remoteCode(err error) string {
	var re *wire.RemoteError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func TestAttachDispatch(t *testing.T) {
	a := newAgent(t)
	s := pipeAttach(t, a)

	ping(t, s)

	var ls api.FsLsResponse
	if err := call(t, s, wire.OpFsLs, api.FsLsRequest{Path: "/workspace"}, &ls); err != nil || ls.Error != nil {
		t.Fatalf("fs.ls: err %v, fs error %+v", err, ls.Error)
	}
	if got := paths(ls.Entries); !slices.Contains(got, "/workspace/repo") || !slices.Contains(got, "/workspace/tmp") {
		t.Fatalf("fs.ls entries %v", got)
	}

	if err := call(t, s, "bogus", nil, nil); remoteCode(err) != wire.CodeUnknownOp {
		t.Fatalf("bogus op: got %v, want code %q", err, wire.CodeUnknownOp)
	}
	if err := call(t, s, wire.OpFsLs, "not an object", nil); remoteCode(err) != wire.CodeBadRequest {
		t.Fatalf("bad args: got %v, want code %q", err, wire.CodeBadRequest)
	}
	if err := call(t, s, wire.OpExecKill, wire.ExecKillArgs{ExecID: "nope"}, nil); remoteCode(err) != wire.CodeUnknownExec {
		t.Fatalf("exec.kill unknown: got %v, want code %q", err, wire.CodeUnknownExec)
	}

	var wr api.FsWriteResponse
	args := wire.FsWriteArgs{Path: "/workspace/repo/a.txt"}
	if err := wire.CallWithBody(ctx10s(t), s, wire.OpFsWrite, args, strings.NewReader("hi"), &wr); err != nil || wr.Error != nil {
		t.Fatalf("fs.write: err %v, fs error %+v", err, wr.Error)
	}
	var rd api.FsReadResponse
	body, err := wire.CallReadBody(ctx10s(t), s, wire.OpFsRead, api.FsReadRequest{Path: "/workspace/repo/a.txt"}, &rd, ReadMaxBytes)
	if err != nil || rd.Encoding == nil || rd.Content != nil {
		t.Fatalf("fs.read: err %v, resp %+v", err, rd)
	}
	if string(body) != "hi" {
		t.Fatalf("fs.read body %q", body)
	}
	big := bytes.Repeat([]byte("x"), 3<<20)
	err = wire.CallWithBody(ctx10s(t), s, wire.OpFsWrite, args, bytes.NewReader(big), &wr)
	if err != nil || wr.Error == nil || wr.Error.Code != api.FsAlreadyExists {
		t.Fatalf("fs.write over existing file with unread body: err %v, resp %+v", err, wr.Error)
	}
}

func TestStreamPanicRecovered(t *testing.T) {
	a := newAgent(t)
	a.ops["test.panic"] = op{fn: func(json.RawMessage, io.Reader) (any, io.Reader, error) { panic("boom") }, readsBody: true}
	s := pipeAttach(t, a)

	body := bytes.NewReader(bytes.Repeat([]byte("x"), 3<<20))
	if err := wire.CallWithBody(ctx10s(t), s, "test.panic", nil, body, nil); remoteCode(err) != wire.CodeInternal {
		t.Fatalf("got %v, want code %q", err, wire.CodeInternal)
	}
	ping(t, s)
}

func TestExecSurvivesDetach(t *testing.T) {
	a := newAgent(t)
	startAgent(t, a)

	s1, exited := procAttach(t, a)
	var started api.ExecStartResponse
	if err := call(t, s1, wire.OpExecStart, wire.ExecStartArgs{Command: "sleep 1; echo z"}, &started); err != nil {
		t.Fatal(err)
	}
	s1.Close()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("attach did not exit after the node side closed")
	}

	s2, _ := procAttach(t, a)
	var st api.ExecStatus
	out, err := wire.CallReadBody(ctx10s(t), s2, wire.OpExecGet,
		wire.ExecGetArgs{ExecID: started.ExecID, WaitSeconds: 3}, &st, OutputCap+4096)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != stateExited || st.ExitCode == nil || *st.ExitCode != 0 || st.Output != "" || string(out) != "z\n" {
		t.Fatalf("status %+v, body %q", st, out)
	}
}

func seed(t *testing.T, s *yamux.Session, kind string, body []byte) error {
	t.Helper()
	return wire.CallWithBody(ctx10s(t), s, wire.OpSeed, wire.SeedArgs{Kind: kind}, bytes.NewReader(body), nil)
}

func TestSeedOnce(t *testing.T) {
	archive := newTar(t).file("a.txt", "hi", 0).bytes()
	junk := bytes.Repeat([]byte("x"), 3<<20)

	a := newAgent(t)
	s := pipeAttach(t, a)
	if err := seed(t, s, "repo", archive); err != nil {
		t.Fatal(err)
	}
	lastArgs := json.RawMessage(`{"kind":"skills","last":true}`)
	if err := wire.CallWithBody(ctx10s(t), s, wire.OpSeed, lastArgs, bytes.NewReader(archive), nil); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"repo", "skills"} {
		if _, err := os.Stat(filepath.Join(a.cfg.WorkspaceRoot, kind, "a.txt")); err != nil {
			t.Fatal(err)
		}
	}
	if IsSeeded(a.cfg.SocketDir) {
		t.Fatal("a seed call wrote the marker; only seed.done may")
	}
	if err := call(t, s, wire.OpSeedDone, nil, nil); err != nil {
		t.Fatalf("seed.done: %v", err)
	}
	if err := seed(t, s, "repo", junk); remoteCode(err) != wire.CodeAlreadySeeded {
		t.Fatalf("seed after seed.done: got %v, want code %q", err, wire.CodeAlreadySeeded)
	}

	b := newAgent(t)
	s = pipeAttach(t, b)
	if err := seed(t, s, "bogus", archive); remoteCode(err) != wire.CodeInvalidKind {
		t.Fatalf("unknown kind: got %v, want code %q", err, wire.CodeInvalidKind)
	}
	err := seed(t, s, "repo", junk)
	var re *wire.RemoteError
	if !errors.As(err, &re) || re.Code != wire.CodeInvalidArchive || !strings.HasPrefix(re.Message, "Invalid or truncated archive") {
		t.Fatalf("invalid archive: got %v", err)
	}
	if err := seed(t, s, "repo", archive); err != nil {
		t.Fatalf("retry after invalid archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.cfg.WorkspaceRoot, "repo", "a.txt")); err != nil {
		t.Fatal(err)
	}
}

func TestSeedDone(t *testing.T) {
	archive := newTar(t).file("a.txt", "hi", 0).bytes()
	a := newAgent(t)
	s := pipeAttach(t, a)
	if err := seed(t, s, "repo", archive); err != nil {
		t.Fatal(err)
	}
	if err := call(t, s, wire.OpSeedDone, nil, nil); err != nil {
		t.Fatalf("seed.done: %v", err)
	}
	if !IsSeeded(a.cfg.SocketDir) {
		t.Fatal("no marker after seed.done")
	}
	if err := call(t, s, wire.OpSeedDone, nil, nil); remoteCode(err) != wire.CodeAlreadySeeded {
		t.Fatalf("second seed.done: got %v, want code %q", err, wire.CodeAlreadySeeded)
	}
	if err := seed(t, s, "skills", archive); remoteCode(err) != wire.CodeAlreadySeeded {
		t.Fatalf("seed after seed.done: got %v, want code %q", err, wire.CodeAlreadySeeded)
	}
}

func dialEgress(t *testing.T, a *Agent) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", a.egressAddr.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return c.(*net.TCPConn)
}

func acceptEgress(t *testing.T, s *yamux.Session) *yamux.Stream {
	t.Helper()
	st, err := s.AcceptStreamWithContext(ctx10s(t))
	if err != nil {
		t.Fatalf("no egress stream: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	var req wire.Request
	if err := wire.ReadMsg(st, &req); err != nil || req.Op != wire.OpEgress {
		t.Fatalf("egress header: %+v, %v", req, err)
	}
	return st
}

func TestEgressStream(t *testing.T) {
	a := newAgent(t)
	startAgent(t, a)
	ping(t, dialAttach(t, a))
	newest := dialAttach(t, a)
	ping(t, newest)

	c := dialEgress(t, a)
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	st := acceptEgress(t, newest)
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(st)
	if err != nil || string(got) != "hello" {
		t.Fatalf("node read %q, %v", got, err)
	}
	if _, err := st.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	st.Close()

	got, err = io.ReadAll(c)
	if err != nil || string(got) != "world" {
		t.Fatalf("client read %q, %v", got, err)
	}
}

func assertClosedSoon(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	n, err := c.Read(make([]byte, 1))
	var ne net.Error
	if n != 0 || err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("connection still open after 1s: n=%d err=%v", n, err)
	}
}

func TestEgressWithoutAttach(t *testing.T) {
	a := newAgent(t)
	startAgent(t, a)
	assertClosedSoon(t, dialEgress(t, a))
}

func TestEgressConnCap(t *testing.T) {
	a := newAgent(t)
	a.egressSlots = make(chan struct{}, 1)
	startAgent(t, a)
	s := dialAttach(t, a)
	ping(t, s)

	dialEgress(t, a)
	acceptEgress(t, s)
	assertClosedSoon(t, dialEgress(t, a))
}

func TestJunkOnSocket(t *testing.T) {
	a := newAgent(t)
	startAgent(t, a)

	c, err := net.Dial("unix", filepath.Join(a.cfg.SocketDir, SocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	junk := make([]byte, 1<<20)
	_, _ = rand.Read(junk)
	junk[0] = 0xff
	go func() { _, _ = c.Write(junk) }()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("junk attach still open after 5s")
	}

	ping(t, dialAttach(t, a))
}

func TestSocketPermissions(t *testing.T) {
	a := newAgent(t)
	if err := os.MkdirAll(a.cfg.SocketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(a.cfg.SocketDir, SocketName)
	if err := os.WriteFile(stale, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	startAgent(t, a)
	for path, want := range map[string]os.FileMode{a.cfg.SocketDir: 0o700, stale: 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode %o, want %o", path, fi.Mode().Perm(), want)
		}
	}
	ping(t, dialAttach(t, a))
}

func sendTruncated(t *testing.T, s *yamux.Session, op wire.Op, args any, payload []byte) wire.Response {
	t.Helper()
	st, err := s.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	raw, _ := json.Marshal(args)
	if err := wire.WriteMsg(st, wire.Request{Op: op, Args: raw}); err != nil {
		t.Fatal(err)
	}
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(payload)))
	if _, err := st.Write(append(chunk, payload...)); err != nil {
		t.Fatal(err)
	}
	st.Close()
	var resp wire.Response
	if err := wire.ReadMsg(st, &resp); err != nil {
		t.Fatalf("no reply to a truncated %s body: %v", op, err)
	}
	return resp
}

func TestTruncatedBodyNotCommitted(t *testing.T) {
	a := newAgent(t)
	s := pipeAttach(t, a)

	resp := sendTruncated(t, s, wire.OpFsWrite, wire.FsWriteArgs{Path: "/workspace/repo/f.txt"}, []byte("partial"))
	var wr api.FsWriteResponse
	_ = json.Unmarshal(resp.Result, &wr)
	if !resp.OK || wr.Error == nil || wr.Error.Code != api.FsExecFailed {
		t.Fatalf("fs.write with truncated body: %+v, fs error %+v", resp, wr.Error)
	}
	if _, err := os.Stat(filepath.Join(a.cfg.WorkspaceRoot, "repo", "f.txt")); !os.IsNotExist(err) {
		t.Fatalf("truncated write left a file: %v", err)
	}

	full := newTar(t).file("a.txt", "a", 0).file("b.txt", "b", 0).bytes()
	cuts := map[string][]byte{"at member boundary": full[:1024], "whole tar, no terminator": full}
	for name, cut := range cuts {
		resp := sendTruncated(t, s, wire.OpSeed, wire.SeedArgs{Kind: "repo"}, cut)
		if resp.OK || resp.Code != wire.CodeInvalidArchive {
			t.Fatalf("seed %s: %+v, want code %q", name, resp, wire.CodeInvalidArchive)
		}
		if entries, _ := os.ReadDir(filepath.Join(a.cfg.WorkspaceRoot, "repo")); len(entries) != 0 {
			t.Fatalf("seed %s left %d entries in repo", name, len(entries))
		}
	}

	var wr2 api.FsWriteResponse
	args := wire.FsWriteArgs{Path: "/workspace/repo/f.txt"}
	if err := wire.CallWithBody(ctx10s(t), s, wire.OpFsWrite, args, strings.NewReader("ok"), &wr2); err != nil || wr2.Error != nil {
		t.Fatalf("retry fs.write: err %v, fs error %+v", err, wr2.Error)
	}
	if err := seed(t, s, "repo", full); err != nil {
		t.Fatalf("retry seed: %v", err)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(a.cfg.WorkspaceRoot, "repo", name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnknownOpDrainsBody(t *testing.T) {
	s := pipeAttach(t, newAgent(t))
	body := bytes.NewReader(bytes.Repeat([]byte("x"), 3<<20))
	if err := wire.CallWithBody(ctx10s(t), s, "bogus", nil, body, nil); remoteCode(err) != wire.CodeUnknownOp {
		t.Fatalf("got %v, want code %q", err, wire.CodeUnknownOp)
	}
}

// An upload cut off by a broken link must leave the workspace as it was, for every op that takes a body.
func TestEveryTruncatedBodyChangesNothing(t *testing.T) {
	//exhaustive:ignore
	args := map[wire.Op]any{
		wire.OpFsWrite: wire.FsWriteArgs{Path: "/workspace/repo/f.txt"},
		wire.OpSeed:    wire.SeedArgs{Kind: "repo"},
	}
	bodies := map[string][]byte{"text": []byte("partial"), "tar": newTar(t).file("a.txt", "a", 0).bytes()}
	a := newAgent(t)
	s := pipeAttach(t, a)
	files := func() (names []string) {
		err := filepath.WalkDir(a.cfg.WorkspaceRoot, func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				names = append(names, p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	before := files()
	for name, o := range a.ops {
		if !o.readsBody {
			continue
		}
		arg, ok := args[name]
		if !ok {
			t.Errorf("give this test arguments for %s", name)
			continue
		}
		for kind, body := range bodies {
			resp := sendTruncated(t, s, name, arg, body)
			var result struct{ Error *api.FsError }
			_ = json.Unmarshal(resp.Result, &result)
			if resp.OK && result.Error == nil {
				t.Errorf("%s took a truncated %s body: %+v", name, kind, resp)
			}
			if after := files(); !slices.Equal(before, after) {
				t.Errorf("%s with a truncated %s body left %v, want %v", name, kind, after, before)
			}
		}
	}
}
