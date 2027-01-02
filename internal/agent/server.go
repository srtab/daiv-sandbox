package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	SocketName     = "agent.sock"
	maxEgressConns = 256
	maxDockerConns = 128
	maxPortConns   = 256
	// MaxStreams is how many streams an agent opens to the node at once: these, and the one that follows the ports.
	MaxStreams = maxEgressConns + maxDockerConns + maxPortConns + 1
)

type Config struct {
	SocketDir     string
	WorkspaceRoot string
	EgressListen  string
	Browser       bool
	SocksListen   string
	Prune         []string

	Docker bool // serve the session engine's Docker API and published ports

	EngineSocket  string // engine mode: where dockerd listens
	EngineCommand []string
}

type Agent struct {
	cfg   Config
	ws    *Workspace
	execs *Execs
	ops   map[wire.Op]op

	seedMu      sync.Mutex
	egressSlots chan struct{}
	dockerSlots chan struct{}
	portSlots   chan struct{}
	ports       *portForwards
	ready       chan struct{}
	egressAddr  net.Addr

	mu       sync.Mutex
	attaches []*yamux.Session
}

type handler func(args json.RawMessage, in io.Reader) (result any, out io.Reader, err error)

type streamHandler func(args json.RawMessage, st net.Conn)

type op struct {
	fn        handler
	stream    streamHandler
	readsBody bool
}

// New builds an agent; a nil cfg.Prune means DefaultPrune.
func New(cfg Config) *Agent {
	prune := cfg.Prune
	if prune == nil {
		prune = DefaultPrune
	}
	a := &Agent{
		cfg:         cfg,
		ws:          &Workspace{Root: cfg.WorkspaceRoot, Prune: prune},
		execs:       NewExecs(os.Environ(), cfg.WorkspaceRoot),
		egressSlots: make(chan struct{}, maxEgressConns),
		dockerSlots: make(chan struct{}, maxDockerConns),
		portSlots:   make(chan struct{}, maxPortConns),
		ready:       make(chan struct{}),
	}
	a.ports = &portForwards{a: a, open: map[string]net.Listener{}, failed: map[string]bool{}, changed: make(chan struct{})}
	if cfg.EngineSocket != "" {
		//exhaustive:ignore
		a.ops = map[wire.Op]op{
			wire.OpPing:        {fn: pingOp},
			wire.OpDockerDial:  {stream: dockerDialOp},
			wire.OpDocker:      {stream: a.engineDocker},
			wire.OpDockerPorts: {stream: a.enginePorts},
		}
		return a
	}
	if cfg.Browser {
		//exhaustive:ignore
		a.ops = map[wire.Op]op{
			wire.OpPing: {fn: pingOp},
			wire.OpDial: {stream: dialOp},
		}
		return a
	}
	//exhaustive:ignore
	a.ops = map[wire.Op]op{
		wire.OpPing:      {fn: pingOp},
		wire.OpDial:      {stream: dialOp},
		wire.OpFsLs:      {fn: plain(a.ws.Ls)},
		wire.OpFsRead:    {fn: a.fsRead},
		wire.OpFsGrep:    {fn: plain(a.ws.Grep)},
		wire.OpFsGlob:    {fn: plain(a.ws.Glob)},
		wire.OpFsEdit:    {fn: plain(a.ws.Edit)},
		wire.OpFsDelete:  {fn: plain(a.ws.Delete)},
		wire.OpFsWrite:   {fn: a.fsWrite, readsBody: true},
		wire.OpExecStart: {fn: a.execStart},
		wire.OpExecGet:   {fn: a.execGet},
		wire.OpExecKill:  {fn: a.execKill},
		wire.OpSeed:      {fn: a.seed, readsBody: true},
		wire.OpSeedDone:  {fn: a.seedDone},
	}
	return a
}

func (a *Agent) Run(ctx context.Context) error {
	ReserveThreads(reservedThreads)
	if err := os.MkdirAll(a.cfg.SocketDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(a.cfg.SocketDir, 0o700); err != nil {
		return err
	}
	ln, err := listenUnix(filepath.Join(a.cfg.SocketDir, SocketName))
	if err != nil {
		return err
	}
	defer ln.Close()
	proxyAddr := a.cfg.EgressListen
	if a.cfg.Browser {
		proxyAddr = a.cfg.SocksListen
	}
	eln, err := net.Listen("tcp", proxyAddr)
	if err != nil {
		return err
	}
	defer eln.Close()
	var dln net.Listener
	if a.cfg.Docker {
		if dln, err = listenUnix(filepath.Join(a.cfg.SocketDir, DockerSocketName)); err != nil {
			return err
		}
		defer dln.Close()
	}
	a.egressAddr = eln.Addr()
	close(a.ready)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var engineDone chan error
	switch {
	case len(a.cfg.EngineCommand) > 0:
		engineDone = make(chan error, 1)
		go func() {
			engineDone <- runEngine(ctx, a.cfg.EngineCommand)
			cancel()
		}()
	case os.Getpid() == 1:
		go a.execs.RunReaper(ctx)
	}
	go func() {
		<-ctx.Done()
		ln.Close()
		eln.Close()
		if dln != nil {
			dln.Close()
		}
		a.closeAttaches()
	}()
	serveProxy := a.forwardEgress
	if a.cfg.Browser {
		serveProxy = a.serveSocks
	}
	go accept(ctx, eln, a.egressSlots, false, serveProxy)
	if dln != nil {
		go a.acceptDocker(ctx, dln)
		go a.forwardPorts(ctx)
	}
	err = a.acceptAttaches(ctx, ln)
	if engineDone != nil {
		cancel()
		return errors.Join(err, <-engineDone)
	}
	return err
}

func (a *Agent) acceptAttaches(ctx context.Context, ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // Run closed the listener because ctx ended
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			log.Printf("accept attach: %v", err)
			pause(ctx)
			continue
		}
		go func() {
			if err := a.ServeAttach(c); err != nil {
				log.Printf("attach: %v", err)
			}
		}()
	}
}

func listenUnix(sock string) (net.Listener, error) {
	if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// accept serves each connection in a slot, until ln closes. Without a free slot a connection waits, or is closed.
func accept(ctx context.Context, ln net.Listener, slots chan struct{}, wait bool, serve func(net.Conn)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("accept on %s: %v", ln.Addr(), err)
			pause(ctx)
			continue
		}
		if !takeSlot(ctx, slots, wait) {
			c.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			serve(c)
		}()
	}
}

func takeSlot(ctx context.Context, slots chan struct{}, wait bool) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	if !wait {
		return false
	}
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func pause(ctx context.Context) { sleep(ctx, 100*time.Millisecond) }

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d) //nolint:gocritic // a warped clock only changes the retry pace
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// ServeAttach serves node calls over rwc until either side closes it; it also becomes the
// attach that receives egress streams until a newer one arrives.
func (a *Agent) ServeAttach(rwc io.ReadWriteCloser) error {
	sess, err := wire.ServerSession(rwc)
	if err != nil {
		rwc.Close()
		return err
	}
	a.mu.Lock()
	a.attaches = append(a.attaches, sess)
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if i := indexOf(a.attaches, sess); i >= 0 {
			a.attaches = append(a.attaches[:i], a.attaches[i+1:]...)
		}
		a.mu.Unlock()
		sess.Close()
	}()
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return nil
		}
		go a.serveStream(st)
	}
}

func indexOf(ss []*yamux.Session, s *yamux.Session) int {
	for i, x := range ss {
		if x == s {
			return i
		}
	}
	return -1
}

func (a *Agent) newestAttach() *yamux.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.attaches) == 0 {
		return nil
	}
	return a.attaches[len(a.attaches)-1]
}

func (a *Agent) closeAttaches() {
	a.mu.Lock()
	attaches := append([]*yamux.Session(nil), a.attaches...)
	a.mu.Unlock()
	for _, s := range attaches {
		s.Close()
	}
}

func (a *Agent) serveStream(st net.Conn) {
	defer st.Close()
	replied := false
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic serving stream: %v\n%s", r, debug.Stack())
			if !replied {
				_ = wire.Reply(st, nil, &wire.RemoteError{Code: wire.CodeInternal, Message: fmt.Sprintf("panic: %v", r)})
			}
		}
	}()
	var req wire.Request
	if err := wire.ReadMsg(st, &req); err != nil {
		return
	}
	o, ok := a.ops[req.Op]
	if !ok || o.readsBody {
		// The caller reads the reply only after sending its whole body.
		defer func() { _, _ = io.Copy(io.Discard, st) }()
	}
	if !ok {
		replied = true
		_ = wire.Reply(st, nil, &wire.RemoteError{Code: wire.CodeUnknownOp, Message: fmt.Sprintf("unknown op %q", req.Op)})
		return
	}
	if o.stream != nil {
		replied = true
		o.stream(req.Args, st)
		return
	}
	var in io.Reader
	if o.readsBody {
		in = wire.NewBodyReader(st)
	}
	result, out, err := o.fn(req.Args, in)
	replied = true
	if err == nil && out != nil {
		err = wire.ReplyWithBody(st, result, out)
	} else {
		err = wire.Reply(st, result, err)
	}
	if err != nil {
		log.Printf("reply to %s: %v", req.Op, err)
	}
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, &wire.RemoteError{Code: wire.CodeBadRequest, Message: "invalid args: " + err.Error()}
	}
	return v, nil
}

func plain[Req, Resp any](f func(Req) Resp) handler {
	return func(raw json.RawMessage, _ io.Reader) (any, io.Reader, error) {
		req, err := decode[Req](raw)
		if err != nil {
			return nil, nil, err
		}
		return f(req), nil, nil
	}
}

func (a *Agent) fsRead(raw json.RawMessage, _ io.Reader) (any, io.Reader, error) {
	req, err := decode[api.FsReadRequest](raw)
	if err != nil {
		return nil, nil, err
	}
	resp, body := a.ws.ReadRaw(req)
	return resp, bytes.NewReader(body), nil
}

func pingOp(json.RawMessage, io.Reader) (any, io.Reader, error) {
	return wire.PingResult{PID: os.Getpid()}, nil, nil
}

func (a *Agent) fsWrite(raw json.RawMessage, in io.Reader) (any, io.Reader, error) {
	args, err := decode[wire.FsWriteArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	return a.ws.Write(args.Path, uint32(args.Mode&0o7777), in), nil, nil
}

func (a *Agent) execStart(raw json.RawMessage, _ io.Reader) (any, io.Reader, error) {
	args, err := decode[wire.ExecStartArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	id, err := a.execs.Start(args.Command, args.Workdir, wire.Seconds(args.TimeoutSeconds), args.Env)
	if err != nil {
		return nil, nil, err
	}
	return api.ExecStartResponse{ExecID: id}, nil, nil
}

func (a *Agent) execGet(raw json.RawMessage, _ io.Reader) (any, io.Reader, error) {
	args, err := decode[wire.ExecGetArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	st, err := a.execs.Get(args.ExecID, wire.Seconds(args.WaitSeconds))
	if err != nil {
		return nil, nil, execErr(err)
	}
	out := strings.NewReader(st.Output)
	st.Output = ""
	return st, out, nil
}

func (a *Agent) execKill(raw json.RawMessage, _ io.Reader) (any, io.Reader, error) {
	args, err := decode[wire.ExecKillArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	if err := a.execs.Kill(args.ExecID, args.TimedOut); err != nil {
		return nil, nil, execErr(err)
	}
	return struct{}{}, nil, nil
}

func execErr(err error) error {
	if errors.Is(err, ErrUnknownExec) {
		return &wire.RemoteError{Code: wire.CodeUnknownExec, Message: err.Error()}
	}
	return err
}

var errAlreadySeeded = &wire.RemoteError{Code: wire.CodeAlreadySeeded, Message: "Session already seeded"}

func (a *Agent) seed(raw json.RawMessage, in io.Reader) (any, io.Reader, error) {
	args, err := decode[wire.SeedArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	a.seedMu.Lock()
	defer a.seedMu.Unlock()
	if IsSeeded(a.cfg.SocketDir) {
		return nil, nil, errAlreadySeeded
	}
	if !seedKinds[args.Kind] {
		return nil, nil, &wire.RemoteError{Code: wire.CodeInvalidKind, Message: fmt.Sprintf("unknown seed kind %q", args.Kind)}
	}
	if err := Seed(a.ws, args.Kind, in); err != nil {
		if errors.Is(err, ErrInvalidArchive) {
			reason := strings.TrimPrefix(err.Error(), ErrInvalidArchive.Error()+": ")
			return nil, nil, &wire.RemoteError{Code: wire.CodeInvalidArchive, Message: reason}
		}
		return nil, nil, err
	}
	return struct{}{}, nil, nil
}

func (a *Agent) seedDone(json.RawMessage, io.Reader) (any, io.Reader, error) {
	a.seedMu.Lock()
	defer a.seedMu.Unlock()
	if IsSeeded(a.cfg.SocketDir) {
		return nil, nil, errAlreadySeeded
	}
	if err := MarkSeeded(a.cfg.SocketDir); err != nil {
		return nil, nil, err
	}
	return struct{}{}, nil, nil
}

func Attach(socketDir string, in io.Reader, out io.Writer) error {
	c, err := net.Dial("unix", filepath.Join(socketDir, SocketName))
	if err != nil {
		return err
	}
	defer c.Close()
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(c, in)
		done <- err
	}()
	go func() {
		_, err := io.Copy(out, c)
		done <- err
	}()
	return <-done
}
