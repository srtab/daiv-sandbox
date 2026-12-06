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
	"testing"
	"time"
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
		n, _ := io.Copy(io.Discard, st)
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
