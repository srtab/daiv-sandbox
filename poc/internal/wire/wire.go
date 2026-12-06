package wire

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

const MaxMsgBytes = 4 << 20

const (
	OpPing      = "ping"
	OpExecStart = "exec.start"
	OpExecGet   = "exec.get"
	OpExecKill  = "exec.kill"
	OpFsLs      = "fs.ls"
	OpFsRead    = "fs.read"
	OpFsGrep    = "fs.grep"
	OpFsGlob    = "fs.glob"
	OpFsWrite   = "fs.write"
	OpFsEdit    = "fs.edit"
	OpFsDelete  = "fs.delete"
	OpSeed      = "seed"
	OpEgress    = "egress"
)

var ErrTooLarge = errors.New("wire: message exceeds maximum size")

type Request struct {
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args,omitempty"`
}

type Response struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Code   string          `json:"code,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

func WriteMsg(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > MaxMsgBytes {
		return ErrTooLarge
	}
	buf := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(buf, uint32(len(data)))
	copy(buf[4:], data)
	_, err = w.Write(buf)
	return err
}

func ReadMsg(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > MaxMsgBytes {
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, n)
	}
	buf, err := io.ReadAll(io.LimitReader(r, int64(n)))
	if err != nil {
		return err
	}
	if len(buf) != int(n) {
		return io.ErrUnexpectedEOF
	}
	return json.Unmarshal(buf, v)
}

func config() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = 1 << 20
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

func ClientSession(rwc io.ReadWriteCloser) (*yamux.Session, error) {
	return yamux.Client(rwc, config())
}

func ServerSession(rwc io.ReadWriteCloser) (*yamux.Session, error) {
	return yamux.Server(rwc, config())
}

func Call(ctx context.Context, s *yamux.Session, op string, args, out any) error {
	return CallWithBody(ctx, s, op, args, nil, out)
}

func CallWithBody(ctx context.Context, s *yamux.Session, op string, args any, body io.Reader, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req := Request{Op: op}
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return err
		}
		req.Args = raw
	}

	st, err := s.OpenStream()
	if err != nil {
		return err
	}
	defer st.Close()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = st.Close()
		case <-stop:
		}
	}()
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}

	err = exchange(st, &req, body, out)
	if errors.Is(err, yamux.ErrTimeout) {
		return context.DeadlineExceeded
	}
	if cerr := ctx.Err(); cerr != nil && err != nil {
		var re *RemoteError
		if !errors.As(err, &re) {
			return cerr
		}
	}
	return err
}

func exchange(st *yamux.Stream, req *Request, body io.Reader, out any) error {
	if err := WriteMsg(st, req); err != nil {
		return err
	}
	if body != nil {
		if _, err := io.Copy(st, body); err != nil {
			return err
		}
		if err := st.Close(); err != nil {
			return err
		}
	}
	var resp Response
	if err := ReadMsg(st, &resp); err != nil {
		return err
	}
	if !resp.OK {
		return &RemoteError{Code: resp.Code, Message: resp.Error}
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

func Reply(stream net.Conn, result any, err error) error {
	var resp Response
	if err != nil {
		resp.Error = err.Error()
		var re *RemoteError
		if errors.As(err, &re) {
			resp.Code, resp.Error = re.Code, re.Message
		}
	} else {
		resp.OK = true
		if result != nil {
			raw, merr := json.Marshal(result)
			if merr != nil {
				return merr
			}
			resp.Result = raw
		}
	}
	return WriteMsg(stream, &resp)
}
