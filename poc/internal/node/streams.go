package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/poc/internal/driver"
	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const (
	maxAgentStreams     = 256
	maxLinkStreams      = 2 * maxAgentStreams
	maxEgressHeader     = 4 << 10
	egressHeaderTimeout = 10 * time.Second
	streamCloseTimeout  = time.Minute
	attachTimeout       = 30 * time.Second
	agentStartWait      = 5 * time.Second
)

// link is the node's yamux client session over one attach to a sandbox's agent. It accepts every
// stream the agent opens (yamux kills a session whose opened stream goes unacknowledged).
type link struct {
	sess   *yamux.Session
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	serve  func(context.Context, net.Conn)
}

// newLink takes ownership of rwc and tap (nil for none); serve handles egress streams, nil refuses them.
func newLink(rwc io.ReadWriteCloser, tap io.WriteCloser, serve func(context.Context, net.Conn)) (*link, error) {
	if tap != nil {
		rwc = &tapConn{ReadWriteCloser: rwc, tap: tap}
	}
	cfg := wire.Config()
	cfg.StreamCloseTimeout = streamCloseTimeout
	sess, err := yamux.Client(rwc, cfg)
	if err != nil {
		rwc.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &link{sess: sess, ctx: ctx, cancel: cancel, slots: make(chan struct{}, maxAgentStreams), serve: serve}
	go l.accept()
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
			log.Printf("node: agent holds %d streams open, closing its attach", l.sess.NumStreams())
			return
		}
		select {
		case l.slots <- struct{}{}:
			go func() {
				defer func() { <-l.slots }()
				l.serveStream(st)
			}()
		default:
			st.Close()
		}
	}
}

func (l *link) serveStream(st *yamux.Stream) {
	defer st.Close()
	_ = st.SetReadDeadline(time.Now().Add(egressHeaderTimeout))
	var req wire.Request
	if err := wire.ReadMsg(io.LimitReader(st, maxEgressHeader), &req); err != nil || req.Op != wire.OpEgress || l.serve == nil {
		return
	}
	_ = st.SetReadDeadline(time.Time{})
	l.serve(l.ctx, egressConn{st})
}

// egressConn lets the proxy half-close: a yamux Close only sends FIN and keeps reading.
type egressConn struct{ *yamux.Stream }

func (c egressConn) CloseWrite() error { return c.Stream.Close() }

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

// do runs call on the session's link; a call that fails because the link broke is retried once
// on a fresh attach, unless body was already sent and cannot be replayed.
func (m *Manager) do(ctx context.Context, id string, body *replayBody, call func(*yamux.Session) error) error {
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
		}
		switch {
		case errors.Is(err, ErrSessionNotFound):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case attempt == 2 || !body.rewind():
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
	if l.closed() {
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
	s := m.slot(id)
	s.attach.Lock()
	defer s.attach.Unlock()
	if l := m.current(id); l != nil {
		return l, nil
	}
	l, err := m.open(ctx, id, cid, false)
	if err != nil {
		return nil, err
	}
	if err := m.install(id, s, l); err != nil {
		return nil, err
	}
	return l, nil
}

// waitAgent attaches to a sandbox it just started, retrying while the agent creates its socket.
func (m *Manager) waitAgent(ctx context.Context, id, cid string) error {
	s := m.slot(id)
	s.attach.Lock()
	defer s.attach.Unlock()
	deadline := time.Now().Add(agentStartWait)
	for delay := 20 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		l, err := m.open(ctx, id, cid, true)
		if err == nil {
			return m.install(id, s, l)
		}
		if errors.Is(err, ErrSessionNotFound) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) || sleep(ctx, delay) != nil {
			return unavailable(err)
		}
	}
}

func (m *Manager) open(ctx context.Context, id, cid string, ping bool) (*link, error) {
	ctx, cancel := context.WithTimeout(ctx, attachTimeout)
	defer cancel()
	rwc, err := m.d.Attach(ctx, cid)
	if err != nil {
		return nil, notFound(err)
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
	var serve func(context.Context, net.Conn)
	if m.proxy != nil {
		serve = func(ctx context.Context, c net.Conn) { m.proxy.ServeConn(ctx, id, c) }
	}
	l, err := newLink(rwc, tap, serve)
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

// install makes l the session's link and closes the one it supersedes; a session removed
// meanwhile gets no link.
func (m *Manager) install(id string, s *slot, l *link) error {
	m.mu.Lock()
	if m.slots[id] != s {
		m.mu.Unlock()
		l.close()
		return ErrSessionNotFound
	}
	old := s.l
	s.l = l
	m.mu.Unlock()
	if old != nil {
		old.close()
	}
	return nil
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

type replayBody struct {
	r      io.Reader
	read   int64
	seeker io.Seeker
	start  int64
}

func newReplayBody(r io.Reader) *replayBody {
	b := &replayBody{r: r}
	if s, ok := r.(io.Seeker); ok {
		if off, err := s.Seek(0, io.SeekCurrent); err == nil {
			b.seeker, b.start = s, off
		}
	}
	return b
}

func (b *replayBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += int64(n)
	if err != nil && err != io.EOF {
		err = &bodyError{err}
	}
	return n, err
}

// rewind readies the body for a retry; false means bytes already sent cannot be sent again.
func (b *replayBody) rewind() bool {
	if b == nil || b.read == 0 {
		return true
	}
	if b.seeker == nil {
		return false
	}
	if _, err := b.seeker.Seek(b.start, io.SeekStart); err != nil {
		return false
	}
	b.read = 0
	return true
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
