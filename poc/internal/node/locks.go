package node

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrBusy = errors.New("node: session is busy")

// Locks holds one lock per session id; the zero value is ready to use.
type Locks struct {
	mu sync.Mutex
	m  map[string]*sessionLock
}

type sessionLock struct {
	ch   chan struct{}
	refs int
}

// Acquire waits up to wait for the session's lock; the returned release may be called more than once.
func (l *Locks) Acquire(ctx context.Context, id string, wait time.Duration) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := l.ref(id)
	held := false
	defer func() {
		if !held {
			l.unref(id, s)
		}
	}()
	select {
	case s.ch <- struct{}{}:
	default:
		if wait <= 0 {
			return nil, ErrBusy
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case s.ch <- struct{}{}:
		case <-t.C:
			return nil, ErrBusy
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	held = true
	var once sync.Once
	return func() {
		once.Do(func() {
			<-s.ch
			l.unref(id, s)
		})
	}, nil
}

func (l *Locks) ref(id string) *sessionLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*sessionLock{}
	}
	s := l.m[id]
	if s == nil {
		s = &sessionLock{ch: make(chan struct{}, 1)}
		l.m[id] = s
	}
	s.refs++
	return s
}

func (l *Locks) unref(id string, s *sessionLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s.refs--; s.refs == 0 {
		delete(l.m, id)
	}
}
