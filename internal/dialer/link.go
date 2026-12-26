package dialer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const openTimeout = 5 * time.Second

var (
	ErrUnavailable = errors.New("dialer unavailable")
	errClosed      = fmt.Errorf("%w: client closed", ErrUnavailable)
)

func ServeLink(rw io.ReadWriteCloser, dialTimeout time.Duration, f Filter) error {
	sess, err := wire.ServerSession(rw)
	if err != nil {
		rw.Close()
		return err
	}
	defer sess.Close()
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			if sess.IsClosed() || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		obs.Go("dialer connection", func() { handle(st, dialTimeout, f) })
	}
}

type Client struct {
	open func(context.Context) (io.ReadWriteCloser, error)

	mu      sync.Mutex
	sess    *yamux.Session
	opening *opening
	closed  bool
}

type opening struct {
	done chan struct{}
	sess *yamux.Session
	err  error
}

func NewClient(open func(context.Context) (io.ReadWriteCloser, error)) *Client {
	return &Client{open: open}
}

func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	sess := c.sess
	c.sess = nil
	c.mu.Unlock()
	if sess == nil {
		return nil
	}
	return sess.Close()
}

// Dial's named says that a policy rule names hostport's host exactly, which lets it resolve to a private address.
func (c *Client) Dial(ctx context.Context, hostport string, named bool) (net.Conn, error) {
	request := hostport
	if named {
		request = namedPrefix + hostport
	}
	if len(request) > maxRequestLine || strings.ContainsAny(hostport, " \r\n") {
		return nil, errors.New("dialer: invalid target")
	}
	var lastErr error
	for range 2 {
		sess, fresh, err := c.session(ctx)
		if err != nil {
			return nil, err
		}
		st, err := sess.OpenStream()
		if err != nil {
			c.drop(sess)
			lastErr = err
			if fresh {
				break
			}
			continue
		}
		return dialStream(ctx, st, request)
	}
	return nil, fmt.Errorf("%w: %w", ErrUnavailable, lastErr)
}

func dialStream(ctx context.Context, st *yamux.Stream, request string) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { st.SetDeadline(time.Unix(1, 0)) })
	err := handshake(st, request)
	if !stop() || err != nil {
		st.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("dialer: %w", ctxErr)
		}
		return nil, err
	}
	st.SetDeadline(time.Time{})
	return linkConn{st}, nil
}

func (c *Client) session(ctx context.Context) (sess *yamux.Session, fresh bool, err error) {
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		return nil, false, errClosed
	case c.sess != nil && !c.sess.IsClosed():
		sess := c.sess
		c.mu.Unlock()
		return sess, false, nil
	case c.opening != nil:
		op := c.opening
		c.mu.Unlock()
		select {
		case <-op.done:
			return op.sess, false, op.err
		case <-ctx.Done():
			return nil, false, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		}
	}
	op := &opening{done: make(chan struct{})}
	c.opening = op
	c.mu.Unlock()

	op.sess, op.err = c.openLink(ctx)

	c.mu.Lock()
	c.opening = nil
	var orphan *yamux.Session
	if op.err == nil {
		if c.closed {
			orphan = op.sess
			op.sess, op.err = nil, errClosed
		} else {
			c.sess = op.sess
		}
	}
	c.mu.Unlock()
	if orphan != nil {
		orphan.Close()
	}
	close(op.done)
	return op.sess, op.err == nil, op.err
}

func (c *Client) openLink(ctx context.Context) (*yamux.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	rw, err := c.open(ctx)
	if errors.Is(err, ErrUnavailable) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	sess, err := wire.ClientSession(rw)
	if err != nil {
		rw.Close()
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return sess, nil
}

func (c *Client) drop(sess *yamux.Session) {
	c.mu.Lock()
	if c.sess == sess {
		c.sess = nil
	}
	c.mu.Unlock()
	sess.Close()
}

// yamux's Close only half-closes: CloseWrite uses that, while Close sets a deadline first so it wakes a blocked Read.
type linkConn struct{ *yamux.Stream }

func (c linkConn) Close() error {
	_ = c.Stream.SetDeadline(time.Now())
	return c.Stream.Close()
}

func (c linkConn) CloseWrite() error { return c.Stream.Close() }
