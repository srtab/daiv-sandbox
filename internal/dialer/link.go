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

func ServeLink(rw io.ReadWriteCloser, dialTimeout time.Duration) error {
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
		obs.Go("dialer connection", func() { handle(st, dialTimeout) })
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
	defer c.mu.Unlock()
	c.closed = true
	if c.sess == nil {
		return nil
	}
	err := c.sess.Close()
	c.sess = nil
	return err
}

// Dial reopens a lost link once; a second failure is returned as is.
func (c *Client) Dial(ctx context.Context, hostport string) (net.Conn, error) {
	if len(hostport) > maxRequestLine || strings.ContainsAny(hostport, "\r\n") {
		return nil, errors.New("dialer: invalid target")
	}
	var lastErr error
	for range 2 {
		sess, err := c.session(ctx)
		if err != nil {
			return nil, err
		}
		st, err := sess.OpenStream()
		if err != nil {
			c.drop(sess)
			lastErr = err
			continue
		}
		return dialStream(ctx, st, hostport)
	}
	return nil, fmt.Errorf("dialer unavailable: %w", lastErr)
}

func dialStream(ctx context.Context, st *yamux.Stream, hostport string) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { st.SetDeadline(time.Unix(1, 0)) })
	err := handshake(st, hostport)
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

func (c *Client) session(ctx context.Context) (*yamux.Session, error) {
	for {
		c.mu.Lock()
		switch {
		case c.closed:
			c.mu.Unlock()
			return nil, errors.New("dialer unavailable: client closed")
		case c.sess != nil && !c.sess.IsClosed():
			sess := c.sess
			c.mu.Unlock()
			return sess, nil
		case c.opening != nil:
			op := c.opening
			c.mu.Unlock()
			select {
			case <-op.done:
				if op.err != nil {
					return nil, op.err
				}
				return op.sess, nil
			case <-ctx.Done():
				return nil, fmt.Errorf("dialer unavailable: %w", ctx.Err())
			}
		}
		op := &opening{done: make(chan struct{})}
		c.opening = op
		c.mu.Unlock()

		op.sess, op.err = c.openLink(ctx)

		c.mu.Lock()
		c.opening = nil
		if op.err == nil {
			if c.closed {
				op.sess.Close()
				op.sess, op.err = nil, errors.New("dialer unavailable: client closed")
			} else {
				c.sess = op.sess
			}
		}
		c.mu.Unlock()
		close(op.done)
		return op.sess, op.err
	}
}

func (c *Client) openLink(ctx context.Context) (*yamux.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	rw, err := c.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("dialer unavailable: %w", err)
	}
	sess, err := wire.ClientSession(rw)
	if err != nil {
		rw.Close()
		return nil, fmt.Errorf("dialer unavailable: %w", err)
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

// yamux's Close only half-closes, which is what the egress proxy expects of CloseWrite.
type linkConn struct{ *yamux.Stream }

func (c linkConn) CloseWrite() error { return c.Stream.Close() }
