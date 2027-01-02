package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	MaxMsgBytes = 4 << 20
	bodyChunk   = 64 << 10
	EgressPort  = 3128
)

// Op names a request on the link.
type Op string

const (
	OpPing      Op = "ping"
	OpExecStart Op = "exec.start"
	OpExecGet   Op = "exec.get"
	OpExecKill  Op = "exec.kill"
	OpFsLs      Op = "fs.ls"
	OpFsRead    Op = "fs.read"
	OpFsGrep    Op = "fs.grep"
	OpFsGlob    Op = "fs.glob"
	OpFsWrite   Op = "fs.write"
	OpFsEdit    Op = "fs.edit"
	OpFsDelete  Op = "fs.delete"
	OpSeed      Op = "seed"
	OpSeedDone  Op = "seed.done"
	OpEgress    Op = "egress"
	OpDial      Op = "dial"
	OpLoopback  Op = "loopback"

	OpDocker      Op = "docker"
	OpDockerPorts Op = "docker.ports"
	OpDockerDial  Op = "docker.dial"
)

const (
	CodeInternal       = "internal"
	CodeBadRequest     = "bad_request"
	CodeUnknownOp      = "unknown_op"
	CodeUnknownExec    = "unknown_exec"
	CodeAlreadySeeded  = "already_seeded"
	CodeInvalidArchive = "invalid_archive"
	CodeInvalidKind    = "invalid_kind"
	CodeRefused        = "refused"
	CodeTooLarge       = "too_large"
)

var (
	ErrTooLarge = errors.New("wire: message exceeds maximum size")
	// ErrStreamOpen wraps a failure to open the call's stream: no byte of the request was sent.
	ErrStreamOpen = errors.New("wire: opening a stream failed")
)

type PingResult struct {
	PID int `json:"pid"`
}

type FsWriteArgs struct {
	Path string `json:"path"`
	Mode int    `json:"mode"`
}

type ExecStartArgs struct {
	Command        string            `json:"command"`
	Workdir        string            `json:"workdir"`
	TimeoutSeconds int               `json:"timeout_seconds"`
	Env            map[string]string `json:"env"`
}

type ExecGetArgs struct {
	ExecID      string `json:"exec_id"`
	WaitSeconds int    `json:"wait_seconds"`
}

type ExecKillArgs struct {
	ExecID   string `json:"exec_id"`
	TimedOut bool   `json:"timed_out,omitempty"`
}

type DialArgs struct {
	Port int `json:"port"`
}

// DockerPorts is the published ports after every change and after a DockerPortsSync, whose Seq it then repeats.
type DockerPorts struct {
	Ports []int  `json:"ports"`
	Seq   uint64 `json:"seq,omitempty"`
}

type DockerPortsSync struct {
	Seq uint64 `json:"seq"`
}

type SeedArgs struct {
	Kind string `json:"kind"`
}

type Request struct {
	Op   Op              `json:"op"`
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
	buf, err := frame(v)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

func frame(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxMsgBytes {
		return nil, ErrTooLarge
	}
	return append(binary.BigEndian.AppendUint32(nil, msgLen(len(data))), data...), nil
}

// msgLen converts a length its caller has bounded by MaxMsgBytes.
func msgLen(n int) uint32 { return uint32(n) } //nolint:gosec // bounded by the caller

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

const (
	DefaultKeepAlive    = 15 * time.Second
	DefaultWriteTimeout = 10 * time.Second
)

// AgentConfig has no clock-driven timers: the sandbox clock is warped under gVisor, so the node owns liveness.
func AgentConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = 1 << 20
	cfg.EnableKeepAlive = false
	cfg.ConnectionWriteTimeout = time.Hour
	cfg.StreamOpenTimeout = 0
	cfg.StreamCloseTimeout = 0
	cfg.LogOutput = io.Discard
	return cfg
}

func NodeConfig(keepAlive, writeTimeout time.Duration) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = 1 << 20
	cfg.KeepAliveInterval = keepAlive
	cfg.ConnectionWriteTimeout = writeTimeout
	cfg.StreamCloseTimeout = time.Minute
	cfg.LogOutput = io.Discard
	return cfg
}

func ClientSession(rwc io.ReadWriteCloser) (*yamux.Session, error) {
	return ClientSessionWith(rwc, NodeConfig(DefaultKeepAlive, DefaultWriteTimeout))
}

func ClientSessionWith(rwc io.ReadWriteCloser, cfg *yamux.Config) (*yamux.Session, error) {
	return yamux.Client(&frameWriter{ReadWriteCloser: rwc}, cfg)
}

func ServerSession(rwc io.ReadWriteCloser) (*yamux.Session, error) {
	return yamux.Server(&frameWriter{ReadWriteCloser: rwc}, AgentConfig())
}

func Call(ctx context.Context, s *yamux.Session, op Op, args, out any) error {
	return CallWithBody(ctx, s, op, args, nil, out)
}

func CallWithBody(ctx context.Context, s *yamux.Session, op Op, args any, body io.Reader, out any) error {
	return roundTrip(ctx, s, op, args, func(st *yamux.Stream, req *Request) error {
		return exchange(st, req, body, out)
	})
}

// CallReadBody is Call for ops answered with ReplyWithBody: it returns the body that follows the
// response, failing with ErrTooLarge past maxBody bytes.
func CallReadBody(ctx context.Context, s *yamux.Session, op Op, args, out any, maxBody int64) ([]byte, error) {
	var body []byte
	err := roundTrip(ctx, s, op, args, func(st *yamux.Stream, req *Request) error {
		if err := exchange(st, req, nil, out); err != nil {
			return err
		}
		var err error
		body, err = readBody(st, maxBody)
		return err
	})
	if err != nil {
		return nil, err
	}
	return body, nil
}

// Open sends a request and, on an OK reply, returns the stream for raw bytes in both directions.
func Open(ctx context.Context, s *yamux.Session, op Op, args any) (*yamux.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req := Request{Op: op}
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		req.Args = raw
	}
	st, err := s.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStreamOpen, err)
	}

	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			_ = st.SetDeadline(time.Now())
		case <-stop:
		}
	}()
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}

	err = WriteMsg(st, &req)
	var resp Response
	if err == nil {
		err = ReadMsg(st, &resp)
	}
	close(stop)
	<-watcherDone

	if err == nil && !resp.OK {
		err = &RemoteError{Code: resp.Code, Message: resp.Error}
	}
	if err != nil {
		_ = st.Close()
		var re *RemoteError
		if cerr := ctx.Err(); cerr != nil && !errors.As(err, &re) {
			return nil, cerr
		}
		if errors.Is(err, yamux.ErrTimeout) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	return st, nil
}

// Splice copies a to b and b to a. EOF on one side half-closes the other, a copy error closes both,
// and both are closed once both directions end.
func Splice(a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	pump := func(dst, src io.ReadWriteCloser) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err != nil {
			abort(dst)
			abort(src)
			return
		}
		halfClose(dst)
	}
	wg.Add(2)
	go pump(a, b)
	go pump(b, a)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// StreamConn is a link stream as a net.Conn: Close also wakes a blocked Read, which a yamux Close leaves waiting.
type StreamConn struct{ *yamux.Stream }

func (c StreamConn) Close() error {
	_ = c.Stream.SetDeadline(time.Now())
	return c.Stream.Close()
}

func (c StreamConn) CloseWrite() error { return c.Stream.Close() }

// Close only half-closes a yamux stream; the deadline also wakes a blocked read.
func abort(c io.Closer) {
	if d, ok := c.(interface{ SetDeadline(time.Time) error }); ok {
		_ = d.SetDeadline(time.Now())
	}
	_ = c.Close()
}

func halfClose(c io.Closer) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func roundTrip(ctx context.Context, s *yamux.Session, op Op, args any, fn func(*yamux.Stream, *Request) error) error {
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
		return fmt.Errorf("%w: %w", ErrStreamOpen, err)
	}
	defer st.Close()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			// Close only half-closes a yamux stream; the deadline also wakes a blocked read.
			_ = st.SetDeadline(time.Now())
			_ = st.Close()
		case <-stop:
		}
	}()
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}

	err = fn(st, &req)
	if cerr := ctx.Err(); cerr != nil && err != nil {
		var re *RemoteError
		if !errors.As(err, &re) {
			return cerr
		}
	}
	if errors.Is(err, yamux.ErrTimeout) {
		return context.DeadlineExceeded
	}
	return err
}

func readBody(r io.Reader, maxBody int64) ([]byte, error) {
	b := &bodyReader{r: r}
	var body []byte
	for {
		if err := b.next(); err == io.EOF {
			return body, nil
		} else if err != nil {
			return nil, err
		}
		if int64(len(body))+int64(b.left) > maxBody {
			return nil, fmt.Errorf("%w: body over %d bytes", ErrTooLarge, maxBody)
		}
		if need := len(body) + int(b.left); need > cap(body) {
			body = append(make([]byte, 0, max(need, 2*cap(body))), body...) //nolint:gocritic // need is at most maxBody
		}
		n, err := io.ReadFull(b, body[len(body):len(body)+int(b.left)])
		body = body[:len(body)+n]
		if err != nil {
			return nil, unexpected(err)
		}
	}
}

// A body is sent as length-prefixed chunks ended by a zero-length chunk, so a sender that stops
// early (reader error, cancel, dead attach) is never mistaken for a complete body.
func writeBody(w io.Writer, body io.Reader) error {
	buf := make([]byte, 4+bodyChunk)
	for {
		n, err := body.Read(buf[4:])
		if n > 0 {
			binary.BigEndian.PutUint32(buf, msgLen(n))
			if _, werr := w.Write(buf[:4+n]); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	_, err := w.Write(make([]byte, 4))
	return err
}

// NewBodyReader reads a body sent by CallWithBody or ReplyWithBody. It returns io.EOF only after
// the terminating chunk; a stream that ends before it yields io.ErrUnexpectedEOF.
func NewBodyReader(r io.Reader) io.Reader {
	return &bodyReader{r: r}
}

type bodyReader struct {
	r    io.Reader
	left uint32
	err  error
}

// next reads chunk headers until one starts a chunk with bytes left in it.
func (b *bodyReader) next() error {
	for b.err == nil && b.left == 0 {
		var hdr [4]byte
		if _, err := io.ReadFull(b.r, hdr[:]); err != nil {
			b.err = unexpected(err)
			break
		}
		n := binary.BigEndian.Uint32(hdr[:])
		switch {
		case n == 0:
			b.err = io.EOF
		case n > MaxMsgBytes:
			b.err = fmt.Errorf("%w: body chunk of %d bytes", ErrTooLarge, n)
		default:
			b.left = n
		}
	}
	return b.err
}

func (b *bodyReader) Read(p []byte) (int, error) {
	if err := b.next(); err != nil {
		return 0, err
	}
	if uint64(len(p)) > uint64(b.left) {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= msgLen(n)
	if err != nil {
		b.err = unexpected(err)
	}
	return n, b.err
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func exchange(st *yamux.Stream, req *Request, body io.Reader, out any) error {
	if err := WriteMsg(st, req); err != nil {
		return err
	}
	if body != nil {
		if err := writeBody(st, body); err != nil {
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

// Reply answers a call. A reply over MaxMsgBytes is replaced by a CodeTooLarge error and one that
// cannot be encoded by a CodeInternal error; the encoding error is still returned.
func Reply(stream net.Conn, result any, err error) error {
	if err != nil {
		resp := Response{Error: err.Error()}
		var re *RemoteError
		if errors.As(err, &re) {
			resp.Code, resp.Error = re.Code, re.Message
		}
		return writeReply(stream, &resp)
	}
	return writeReply(stream, &okResponse{OK: true, Result: result})
}

// ReplyWithBody sends a *bytes.Reader body of at most MaxMsgBytes in the same write as the reply.
func ReplyWithBody(stream net.Conn, result any, body io.Reader) error {
	if br, ok := body.(*bytes.Reader); ok && br.Len() <= MaxMsgBytes {
		if head, err := frame(&okResponse{OK: true, Result: result}); err == nil {
			n := br.Len()
			buf := slices.Grow(head, 8+n)
			if n > 0 {
				buf = binary.BigEndian.AppendUint32(buf, msgLen(n))
				buf = buf[:len(buf)+n]
				_, _ = br.Read(buf[len(buf)-n:])
			}
			_, err = stream.Write(append(buf, 0, 0, 0, 0))
			return err
		}
	}
	if err := Reply(stream, result, nil); err != nil {
		return err
	}
	return writeBody(stream, body)
}

type okResponse struct {
	OK     bool `json:"ok"`
	Result any  `json:"result,omitempty"`
}

func writeReply(w io.Writer, resp any) error {
	buf, encErr := frame(resp)
	if encErr != nil {
		code := CodeInternal
		if errors.Is(encErr, ErrTooLarge) {
			code = CodeTooLarge
		}
		buf, _ = frame(&Response{Code: code, Error: "reply could not be sent: " + encErr.Error()})
	}
	if _, err := w.Write(buf); err != nil {
		return err
	}
	if encErr != nil {
		return fmt.Errorf("wire: replied with an error instead: %w", encErr)
	}
	return nil
}

// Seconds converts a request's seconds to a Duration, saturating instead of overflowing.
func Seconds(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	if int64(n) > math.MaxInt64/int64(time.Second) {
		return math.MaxInt64
	}
	return time.Duration(n) * time.Second //nolint:gocritic // bounded above
}
