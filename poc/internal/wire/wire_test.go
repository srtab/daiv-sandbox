package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/hashicorp/yamux"
)

func TestMsgRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Request{Op: OpFsLs, Args: json.RawMessage(`{"path":"/workspace"}`)}
	if err := WriteMsg(&buf, in); err != nil {
		t.Fatal(err)
	}
	var out Request
	if err := ReadMsg(&buf, &out); err != nil {
		t.Fatal(err)
	}
	if out.Op != in.Op || string(out.Args) != string(in.Args) {
		t.Fatalf("got %+v want %+v", out, in)
	}
}

func TestReadMsgTooLarge(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxMsgBytes+1)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := ReadMsg(bytes.NewReader(hdr[:]), &Request{})
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v want ErrTooLarge", err)
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 1<<20 {
		t.Fatalf("allocated %d bytes", d)
	}
}

func TestReadMsgClaimedSizeNotAllocated(t *testing.T) {
	data := []byte{0x00, 0x40, 0x00, 0x00}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := ReadMsg(bytes.NewReader(data), &Request{})
	runtime.ReadMemStats(&after)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 1<<20 {
		t.Fatalf("allocated %d bytes for a 4-byte input", d)
	}
}

func TestReadMsgTruncated(t *testing.T) {
	data := []byte{0, 0, 0, 10, 'a', 'b', 'c'}
	err := ReadMsg(bytes.NewReader(data), &Request{})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v want ErrUnexpectedEOF", err)
	}
}

func TestCallOverPipe(t *testing.T) {
	a, b := net.Pipe()
	cli, err := ClientSession(a)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ServerSession(b)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	defer srv.Close()

	go func() {
		for {
			st, err := srv.Accept()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				var req Request
				if err := ReadMsg(st, &req); err != nil {
					return
				}
				if req.Op == "fail" {
					_ = Reply(st, nil, &RemoteError{Code: "x", Message: "boom"})
					return
				}
				_ = Reply(st, json.RawMessage(req.Args), nil)
			}()
		}
	}()

	var out map[string]string
	if err := Call(context.Background(), cli, OpPing, map[string]string{"k": "v"}, &out); err != nil {
		t.Fatal(err)
	}
	if out["k"] != "v" {
		t.Fatalf("got %v", out)
	}

	err = Call(context.Background(), cli, "fail", nil, nil)
	var re *RemoteError
	if !errors.As(err, &re) || re.Code != "x" || re.Message != "boom" {
		t.Fatalf("got %v", err)
	}
}

func TestCallWithBodyHalfClose(t *testing.T) {
	a, b := net.Pipe()
	cli, _ := ClientSession(a)
	srv, _ := ServerSession(b)
	defer cli.Close()
	defer srv.Close()

	const size = 3 << 20
	got := make(chan int, 1)
	go func() {
		st, err := srv.Accept()
		if err != nil {
			return
		}
		defer st.Close()
		var req Request
		if err := ReadMsg(st, &req); err != nil {
			return
		}
		n, _ := io.Copy(io.Discard, NewBodyReader(st))
		got <- int(n)
		_ = Reply(st, map[string]int{"n": int(n)}, nil)
	}()

	body := bytes.NewReader(bytes.Repeat([]byte("x"), size))
	var out map[string]int
	if err := CallWithBody(context.Background(), cli, OpSeed, nil, body, &out); err != nil {
		t.Fatal(err)
	}
	if n := <-got; n != size || out["n"] != size {
		t.Fatalf("server saw %d, reply %v", n, out)
	}
}

func TestCallHonoursContext(t *testing.T) {
	a, b := net.Pipe()
	cli, _ := ClientSession(a)
	srv, _ := ServerSession(b)
	defer cli.Close()
	defer srv.Close()
	go func() {
		st, err := srv.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, st)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Call(ctx, cli, OpPing, nil, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Call hung past ctx deadline")
	}
}

func TestCallCancelUnblocksRead(t *testing.T) {
	a, b := net.Pipe()
	cli, _ := ClientSession(a)
	srv, _ := ServerSession(b)
	defer cli.Close()
	defer srv.Close()
	go func() {
		st, err := srv.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, st)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Call(ctx, cli, OpPing, nil, nil) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Call kept waiting for a reply after its ctx was cancelled")
	}
}

func TestBothSidesOpenStreams(t *testing.T) {
	a, b := net.Pipe()
	cli, _ := ClientSession(a)
	srv, _ := ServerSession(b)
	defer cli.Close()
	defer srv.Close()
	go func() {
		st, err := cli.Accept()
		if err != nil {
			return
		}
		var req Request
		if ReadMsg(st, &req) == nil {
			_ = Reply(st, req.Op, nil)
		}
		st.Close()
	}()
	var out string
	if err := Call(context.Background(), srv, OpEgress, nil, &out); err != nil || out != OpEgress {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func sessionPair(t *testing.T) (cli, srv *yamux.Session) {
	t.Helper()
	a, b := net.Pipe()
	cli, err := ClientSession(a)
	if err != nil {
		t.Fatal(err)
	}
	srv, err = ServerSession(b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cli.Close()
		srv.Close()
	})
	return cli, srv
}

func TestCallStreamOpenFailure(t *testing.T) {
	cli, srv := sessionPair(t)
	received := make(chan Request, 1)
	serve(srv, func(st net.Conn, req Request) { received <- req })

	err := Call(context.Background(), cli, OpPing, nil, nil)
	if err == nil || errors.Is(err, ErrStreamOpen) {
		t.Fatalf("call answered without a reply = %v, want a failure that is not ErrStreamOpen", err)
	}
	<-received

	cli.Close()
	err = Call(context.Background(), cli, OpPing, nil, nil)
	if !errors.Is(err, ErrStreamOpen) || !errors.Is(err, yamux.ErrSessionShutdown) {
		t.Fatalf("call on a closed session = %v, want ErrStreamOpen wrapping yamux.ErrSessionShutdown", err)
	}
}

func serve(srv *yamux.Session, handle func(st net.Conn, req Request)) {
	go func() {
		for {
			st, err := srv.Accept()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				var req Request
				if ReadMsg(st, &req) == nil {
					handle(st, req)
				}
			}()
		}
	}()
}

func TestReplyFallsBackToInternalError(t *testing.T) {
	cases := map[string]any{
		"unencodable": func() {},
		"oversized":   strings.Repeat("x", MaxMsgBytes),
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			cli, srv := sessionPair(t)
			replyErr := make(chan error, 1)
			serve(srv, func(st net.Conn, _ Request) { replyErr <- Reply(st, result, nil) })

			err := Call(context.Background(), cli, OpPing, nil, nil)
			var re *RemoteError
			if !errors.As(err, &re) || re.Code != CodeInternal {
				t.Fatalf("got %v, want RemoteError code %q", err, CodeInternal)
			}
			if err := <-replyErr; err == nil {
				t.Fatal("Reply reported success for a reply it could not send")
			}
		})
	}
}

func TestCallReadBody(t *testing.T) {
	cli, srv := sessionPair(t)
	body := bytes.Repeat([]byte("0123456789abcdef"), (MaxMsgBytes+1<<20)/16)
	serve(srv, func(st net.Conn, req Request) {
		switch req.Op {
		case "fail":
			_ = Reply(st, nil, &RemoteError{Code: "x", Message: "boom"})
		case "abort":
			_ = ReplyWithBody(st, map[string]int{"n": len(body)}, failingAfter(64<<10, errors.New("reader died")))
		default:
			_ = ReplyWithBody(st, map[string]int{"n": len(body)}, bytes.NewReader(body))
		}
	})
	ctx := context.Background()

	var out map[string]int
	got, err := CallReadBody(ctx, cli, OpExecGet, nil, &out, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) || out["n"] != len(body) {
		t.Fatalf("body %d bytes (want %d), header %v", len(got), len(body), out)
	}

	got, err = CallReadBody(ctx, cli, OpExecGet, nil, &out, int64(len(body)-1))
	if !errors.Is(err, ErrTooLarge) || got != nil {
		t.Fatalf("got %d bytes, err %v; want ErrTooLarge", len(got), err)
	}

	got, err = CallReadBody(ctx, cli, "fail", nil, &out, 1)
	var re *RemoteError
	if !errors.As(err, &re) || re.Code != "x" || got != nil {
		t.Fatalf("got %q, err %v", got, err)
	}

	got, err = CallReadBody(ctx, cli, "abort", nil, &out, int64(len(body)))
	if !errors.Is(err, io.ErrUnexpectedEOF) || got != nil {
		t.Fatalf("aborted body: got %d bytes, err %v; want ErrUnexpectedEOF", len(got), err)
	}
}

func failingAfter(n int, err error) io.Reader {
	return io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("x"), n)), iotest.ErrReader(err))
}

func TestCallWithBodyAbortIsNotEOF(t *testing.T) {
	cli, srv := sessionPair(t)
	type result struct {
		n   int64
		err error
	}
	seen := make(chan result, 1)
	serve(srv, func(st net.Conn, _ Request) {
		n, err := io.Copy(io.Discard, NewBodyReader(st))
		seen <- result{n, err}
	})

	aborted := errors.New("upload aborted")
	if err := CallWithBody(context.Background(), cli, OpFsWrite, nil, failingAfter(64<<10, aborted), nil); !errors.Is(err, aborted) {
		t.Fatalf("CallWithBody: got %v, want the body reader's error", err)
	}
	if r := <-seen; r.n != 64<<10 || !errors.Is(r.err, io.ErrUnexpectedEOF) {
		t.Fatalf("server read %d bytes, err %v; want 65536, ErrUnexpectedEOF", r.n, r.err)
	}
}

func TestBodyReaderRejectsOversizedChunk(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxMsgBytes+1)
	n, err := io.Copy(io.Discard, NewBodyReader(bytes.NewReader(hdr[:])))
	if n != 0 || !errors.Is(err, ErrTooLarge) {
		t.Fatalf("read %d bytes, err %v; want ErrTooLarge", n, err)
	}
}

type discardConn struct{ net.Conn }

func (discardConn) Write(p []byte) (int, error) { return len(p), nil }

func TestReplyWithBodyDoesNotCopyStringBody(t *testing.T) {
	body := strings.Repeat("x", 8<<20)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := ReplyWithBody(discardConn{}, map[string]int{"n": 1}, strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if d := after.TotalAlloc - before.TotalAlloc; d > 1<<20 {
		t.Fatalf("allocated %d bytes to stream an %d-byte body", d, len(body))
	}
}

func TestAgentConfigHasNoClockTimers(t *testing.T) {
	cfg := AgentConfig()
	if cfg.EnableKeepAlive || cfg.ConnectionWriteTimeout != time.Hour || cfg.StreamOpenTimeout != 0 ||
		cfg.StreamCloseTimeout != 0 || cfg.MaxStreamWindowSize != 1<<20 {
		t.Fatalf("unexpected agent config: %+v", cfg)
	}
	if err := yamux.VerifyConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestNodeConfig(t *testing.T) {
	cfg := NodeConfig(15*time.Second, 10*time.Second)
	if !cfg.EnableKeepAlive || cfg.KeepAliveInterval != 15*time.Second || cfg.ConnectionWriteTimeout != 10*time.Second ||
		cfg.StreamCloseTimeout != time.Minute {
		t.Fatalf("unexpected node config: %+v", cfg)
	}
	if err := yamux.VerifyConfig(cfg); err != nil {
		t.Fatal(err)
	}
}
