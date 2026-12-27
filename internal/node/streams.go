package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	maxAgentStreams     = agent.MaxStreams + 64 // the agent reuses a slot before the node has freed it
	maxLinkStreams      = 2 * maxAgentStreams
	maxEgressHeader     = 4 << 10
	egressHeaderTimeout = 10 * time.Second
	attachTimeout       = 30 * time.Second
)

// agentStartWait is a variable for the tests.
var agentStartWait = 5 * time.Second

var ErrBrowserNotRunning = errors.New("browser is not running")

// link is the node's yamux client session over one attach to a sandbox's or a browser's agent. It
// accepts every stream the agent opens (yamux kills a session whose opened stream goes unacknowledged).
type link struct {
	sess   *yamux.Session
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	serve  streamServer
}

// streamServer serves a stream the agent opened, after its request; returning closes the stream.
type streamServer func(ctx context.Context, req wire.Request, c net.Conn)

// newLink takes ownership of rwc and tap (nil for none); serve handles the agent's streams, nil refuses them.
func newLink(rwc io.ReadWriteCloser, tap io.WriteCloser, serve streamServer, cfg *yamux.Config) (*link, error) {
	if tap != nil {
		rwc = &tapConn{ReadWriteCloser: rwc, tap: tap}
	}
	sess, err := wire.ClientSessionWith(rwc, cfg)
	if err != nil {
		rwc.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &link{sess: sess, ctx: ctx, cancel: cancel, slots: make(chan struct{}, maxAgentStreams), serve: serve}
	obs.Go("accept agent streams", l.accept)
	return l, nil
}

func (l *link) closed() bool { return l.sess.IsClosed() }

func (l *link) close() {
	l.cancel()
	l.sess.Close()
}

func (l *link) accept() {
	defer l.close()
	for {
		st, err := l.sess.AcceptStream()
		if err != nil {
			if l.closed() {
				return
			}
			continue
		}
		// Streams the agent never closes outlive their handler; past this many, drop the attach.
		if l.sess.NumStreams() > maxLinkStreams {
			slog.Warn("agent holds too many streams open, closing its attach", "streams", l.sess.NumStreams())
			return
		}
		select {
		case l.slots <- struct{}{}:
			obs.Go("serve agent stream", func() {
				defer func() { <-l.slots }()
				l.serveStream(st)
			})
		default:
			st.Close()
		}
	}
}

func (l *link) serveStream(st *yamux.Stream) {
	defer st.Close()
	_ = st.SetReadDeadline(time.Now().Add(egressHeaderTimeout))
	var req wire.Request
	if err := wire.ReadMsg(io.LimitReader(st, maxEgressHeader), &req); err != nil || l.serve == nil {
		return
	}
	_ = st.SetReadDeadline(time.Time{})
	l.serve(l.ctx, req, wire.StreamConn{Stream: st})
}

func egressOnly(serve func(context.Context, net.Conn)) streamServer {
	return func(ctx context.Context, req wire.Request, c net.Conn) {
		if req.Op == wire.OpEgress {
			serve(ctx, c)
		}
	}
}

func (m *Manager) sandboxStreams(id string) streamServer {
	return func(ctx context.Context, req wire.Request, c net.Conn) {
		//exhaustive:ignore
		switch req.Op {
		case wire.OpEgress:
			m.serveEgress(ctx, id, c)
		case wire.OpDocker, wire.OpDockerPorts, wire.OpDockerDial:
			m.spliceEngine(ctx, id, req, c)
		}
	}
}

func (m *Manager) serveEgress(ctx context.Context, id string, c net.Conn) {
	if m.proxy != nil {
		m.proxy.ServeConn(ctx, id, c)
	}
}

func (m *Manager) browserStreams(id string) streamServer {
	return func(ctx context.Context, req wire.Request, c net.Conn) {
		switch {
		case req.Op == wire.OpEgress && m.proxy != nil:
			m.proxy.ServeBrowserConn(ctx, id, c)
		case req.Op == wire.OpLoopback:
			m.spliceLoopback(ctx, id, req.Args, c)
		}
	}
}

type tapConn struct {
	io.ReadWriteCloser
	tap io.WriteCloser
}

func (c *tapConn) Write(p []byte) (int, error) {
	if _, err := c.tap.Write(p); err != nil {
		return 0, err
	}
	return c.ReadWriteCloser.Write(p)
}

func (c *tapConn) Close() error {
	err := c.ReadWriteCloser.Close()
	c.tap.Close()
	return err
}

type slot struct {
	attach sync.Mutex
	l      *link // guarded by Manager.mu
}

// repeatable must name every op (the exhaustive linter checks it): a false one is never sent twice.
var repeatable = map[wire.Op]bool{
	wire.OpPing:        true,
	wire.OpExecStart:   false,
	wire.OpExecGet:     true,
	wire.OpExecKill:    false,
	wire.OpFsLs:        true,
	wire.OpFsRead:      true,
	wire.OpFsGrep:      true,
	wire.OpFsGlob:      true,
	wire.OpFsWrite:     false,
	wire.OpFsEdit:      false,
	wire.OpFsDelete:    false,
	wire.OpSeed:        false,
	wire.OpSeedDone:    false,
	wire.OpEgress:      false,
	wire.OpDial:        false,
	wire.OpLoopback:    false,
	wire.OpDocker:      false,
	wire.OpDockerPorts: false,
	wire.OpDockerDial:  false,
}

// do runs call on the session's link. When the link breaks, the call is retried once on a fresh
// attach only if op is repeatable or its request never left the node: a duplicate is worse than a 503.
func (m *Manager) do(ctx context.Context, id string, op wire.Op, call func(*yamux.Session) error) error {
	cid, err := m.resolve(id)
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		l, err := m.link(ctx, id, cid)
		if err == nil {
			if err = call(l.sess); err == nil || !broken(l, err) {
				return err
			}
			m.drop(id, l)
			if !repeatable[op] && !errors.Is(err, wire.ErrStreamOpen) {
				return unavailable(err)
			}
		}
		switch {
		case errors.Is(err, ErrSessionNotFound):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case attempt == 2:
			return unavailable(err)
		}
	}
}

var linkErrors = []error{
	yamux.ErrSessionShutdown, yamux.ErrStreamClosed, yamux.ErrConnectionReset, yamux.ErrConnectionWriteTimeout,
	yamux.ErrKeepAliveTimeout, yamux.ErrRemoteGoAway, io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed,
	driver.ErrUnavailable,
}

// broken reports whether err means the link is unusable; agent replies and caller faults never do.
func broken(l *link, err error) bool {
	var re *wire.RemoteError
	var be *bodyError
	if errors.As(err, &re) || errors.As(err, &be) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if l.closed() || errors.Is(err, wire.ErrStreamOpen) {
		return true
	}
	for _, target := range linkErrors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (m *Manager) link(ctx context.Context, id, cid string) (*link, error) {
	if l := m.current(id); l != nil {
		return l, nil
	}
	if _, err := m.inspect(ctx, cid); err != nil {
		return nil, err
	}
	return m.attach(ctx, id, cid, m.sandboxStreams(id), ErrSessionNotFound)
}

func browserKey(id string) string { return id + "/browser" }

func (m *Manager) browserLink(ctx context.Context, id string) (*link, error) {
	if _, err := m.resolve(id); err != nil {
		return nil, err
	}
	key := browserKey(id)
	if l := m.current(key); l != nil {
		return l, nil
	}
	st, err := m.d.FindBrowser(ctx, m.cfg.Node, id)
	switch {
	case errors.Is(err, driver.ErrNotFound):
		return nil, ErrBrowserNotRunning
	case err != nil:
		return nil, err
	case !st.Running:
		return nil, ErrBrowserNotRunning
	}
	return m.attach(ctx, key, st.ID, m.browserStreams(id), ErrBrowserNotRunning)
}

// attach links slot key to container cid's agent unless another caller just did; gone means cid
// or the slot was removed.
func (m *Manager) attach(ctx context.Context, key, cid string, serve streamServer, gone error) (*link, error) {
	s := m.slot(key)
	s.attach.Lock()
	defer s.attach.Unlock()
	if l := m.current(key); l != nil {
		return l, nil
	}
	l, err := m.open(ctx, cid, serve, false)
	if errors.Is(err, driver.ErrNotFound) {
		return nil, gone
	}
	if err != nil {
		return nil, err
	}
	if !m.install(key, s, l) {
		return nil, gone
	}
	return l, nil
}

// waitAgent attaches to a sandbox it just started, retrying while the agent creates its socket.
func (m *Manager) waitAgent(ctx context.Context, id, cid string) error {
	return m.waitLink(ctx, id, cid, m.sandboxStreams(id), ErrSessionNotFound)
}

func (m *Manager) waitBrowserAgent(ctx context.Context, id, browserID string) error {
	return m.waitLink(ctx, browserKey(id), browserID, m.browserStreams(id), ErrBrowserNotRunning)
}

func (m *Manager) waitLink(ctx context.Context, key, cid string, serve streamServer, gone error) error {
	s := m.slot(key)
	s.attach.Lock()
	defer s.attach.Unlock()
	deadline := time.Now().Add(agentStartWait)
	for delay := 20 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		l, err := m.open(ctx, cid, serve, true)
		if err == nil {
			if !m.install(key, s, l) {
				return gone
			}
			return nil
		}
		if errors.Is(err, driver.ErrNotFound) {
			return gone
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) || sleep(ctx, delay) != nil {
			return unavailable(err)
		}
	}
}

func (m *Manager) open(ctx context.Context, cid string, serve streamServer, ping bool) (*link, error) {
	ctx, cancel := context.WithTimeout(ctx, attachTimeout)
	defer cancel()
	rwc, err := m.d.Attach(ctx, cid)
	if err != nil {
		return nil, err
	}
	var tap io.WriteCloser
	if m.cfg.FrameTapFile != "" {
		f, err := os.OpenFile(m.cfg.FrameTapFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			rwc.Close()
			return nil, err
		}
		tap = f
	}
	l, err := newLink(rwc, tap, serve, wire.NodeConfig(m.cfg.LinkKeepAlive, m.cfg.LinkWriteTimeout))
	if err != nil {
		return nil, err
	}
	if ping {
		if err := wire.Call(ctx, l.sess, wire.OpPing, nil, nil); err != nil {
			l.close()
			return nil, err
		}
	}
	return l, nil
}

func (m *Manager) slot(id string) *slot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slots[id]
	if s == nil {
		s = &slot{}
		m.slots[id] = s
	}
	return s
}

func (m *Manager) current(id string) *link {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.slots[id]; s != nil && s.l != nil && !s.l.closed() {
		return s.l
	}
	return nil
}

// install makes l the slot's link and closes the one it supersedes; a slot removed meanwhile
// gets no link, and install reports false.
func (m *Manager) install(key string, s *slot, l *link) bool {
	m.mu.Lock()
	if m.slots[key] != s {
		m.mu.Unlock()
		l.close()
		return false
	}
	old := s.l
	s.l = l
	m.mu.Unlock()
	if old != nil {
		old.close()
	}
	return true
}

func (m *Manager) drop(id string, l *link) {
	l.close()
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.slots[id]; s != nil && s.l == l {
		s.l = nil
	}
}

func (m *Manager) closeLink(id string) {
	m.mu.Lock()
	var l *link
	if s := m.slots[id]; s != nil {
		l, s.l = s.l, nil
	}
	m.mu.Unlock()
	if l != nil {
		l.close()
	}
}

func (m *Manager) forget(id string) {
	m.mu.Lock()
	var l *link
	if s := m.slots[id]; s != nil {
		l = s.l
		delete(m.slots, id)
	}
	m.mu.Unlock()
	if l != nil {
		l.close()
	}
}

// bodyError marks a failure to read the caller's body, which says nothing about the link.
type bodyError struct{ err error }

func (e *bodyError) Error() string { return e.err.Error() }
func (e *bodyError) Unwrap() error { return e.err }

type bodyReader struct{ r io.Reader }

func (b bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		err = &bodyError{err}
	}
	return n, err
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func unavailable(err error) error {
	if errors.Is(err, driver.ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", driver.ErrUnavailable, err)
}
