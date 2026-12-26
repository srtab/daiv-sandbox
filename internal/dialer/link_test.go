package dialer

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func echoVia(t *testing.T, cl *Client, upstream string) {
	t.Helper()
	conn, err := cl.Dial(context.Background(), upstream, true)
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Error(err)
		return
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hello" {
		t.Errorf("got %q, %v", buf, err)
	}
}

func TestClientDialsThroughLink(t *testing.T) {
	echoVia(t, linkClient(t), echoServer(t))
}

func TestClientReportsDialError(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, err := linkClient(t).Dial(context.Background(), addr, true)
	if err == nil || !strings.HasPrefix(err.Error(), "dialer: ") || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("got %v", err)
	}
}

func TestClientReopensAfterLinkLoss(t *testing.T) {
	var opens atomic.Int32
	servers := make(chan io.Closer, 2)
	cl := NewClient(func(context.Context) (io.ReadWriteCloser, error) {
		opens.Add(1)
		a, b := net.Pipe()
		servers <- b
		go ServeLink(b, 2*time.Second, Filter{})
		return a, nil
	})
	defer cl.Close()
	upstream := echoServer(t)
	echoVia(t, cl, upstream)
	(<-servers).Close()
	echoVia(t, cl, upstream)
	if got := opens.Load(); got != 2 {
		t.Fatalf("open called %d times, want 2", got)
	}
}

func TestClientFailsFastWhenOpenFails(t *testing.T) {
	cause := errors.New("docker refused")
	cl := NewClient(func(context.Context) (io.ReadWriteCloser, error) { return nil, cause })
	defer cl.Close()
	start := time.Now()
	_, err := cl.Dial(context.Background(), "example.com:80", false)
	if err == nil || !strings.Contains(err.Error(), "dialer unavailable") || !errors.Is(err, cause) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestClientDialAfterClose(t *testing.T) {
	var opens atomic.Int32
	cl := NewClient(func(context.Context) (io.ReadWriteCloser, error) {
		opens.Add(1)
		a, b := net.Pipe()
		go ServeLink(b, 2*time.Second, Filter{})
		return a, nil
	})
	echoVia(t, cl, echoServer(t))
	cl.Close()
	if _, err := cl.Dial(context.Background(), "example.com:80", false); err == nil {
		t.Fatal("want error after Close")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("open called %d times, want 1", got)
	}
}

func TestConcurrentDials(t *testing.T) {
	var opens atomic.Int32
	cl := NewClient(func(context.Context) (io.ReadWriteCloser, error) {
		opens.Add(1)
		a, b := net.Pipe()
		go ServeLink(b, 2*time.Second, Filter{})
		return a, nil
	})
	defer cl.Close()
	upstream := echoServer(t)
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			echoVia(t, cl, upstream)
		}()
	}
	wg.Wait()
	if got := opens.Load(); got != 1 {
		t.Fatalf("open called %d times, want 1", got)
	}
}

func TestClientConnCloseUnblocksRead(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			io.Copy(io.Discard, c)
		}
	}()
	conn, err := linkClient(t).Dial(context.Background(), ln.Addr().String(), true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		conn.Read(make([]byte, 1))
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	conn.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Read still blocked after Close")
	}
}

func TestClientOpensOnceWhenFreshLinkIsDead(t *testing.T) {
	var opens atomic.Int32
	cl := NewClient(func(context.Context) (io.ReadWriteCloser, error) {
		opens.Add(1)
		a, b := net.Pipe()
		b.Close()
		return a, nil
	})
	defer cl.Close()
	if _, err := cl.Dial(context.Background(), "example.com:80", false); err == nil {
		t.Fatal("want error")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("open called %d times, want 1", got)
	}
}
