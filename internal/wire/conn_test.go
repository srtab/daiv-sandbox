package wire

import (
	"io"
	"net"
	"testing"
	"time"
)

func streamPair(t *testing.T) (a, b StreamConn) {
	t.Helper()
	cli, srv := sessionPair(t)
	st, err := cli.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	acc, err := srv.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	return StreamConn{st}, StreamConn{acc}
}

func TestStreamConnCloseWakesBlockedCalls(t *testing.T) {
	for name, blocked := range map[string]func(net.Conn) error{
		"Read":  func(c net.Conn) error { _, err := c.Read(make([]byte, 1)); return err },
		"Write": func(c net.Conn) error { _, err := c.Write(make([]byte, 4<<20)); return err },
	} {
		t.Run(name, func(t *testing.T) {
			conn, _ := streamPair(t)
			done := make(chan error, 1)
			go func() { done <- blocked(conn) }()
			time.Sleep(20 * time.Millisecond)
			_ = conn.Close()
			select {
			case err := <-done:
				if err == nil {
					t.Error("succeeded on a closed connection")
				}
			case <-time.After(5 * time.Second):
				t.Error("still blocked 5 s after Close")
			}
		})
	}
}

// Whichever side of a relay ends, and however, Splice returns: the pairs cover every conn the services relay.
func TestSpliceEndsHoweverAPeerEnds(t *testing.T) {
	pairs := map[string]func(t *testing.T) (far, near net.Conn){
		"tcp":          func(t *testing.T) (net.Conn, net.Conn) { a, b := tcpPair(t); return a, b },
		"stream":       func(t *testing.T) (net.Conn, net.Conn) { a, b := streamPair(t); return a, b },
		"yamux.Stream": func(t *testing.T) (net.Conn, net.Conn) { a, b := streamPair(t); return a.Stream, b.Stream },
		"net.Pipe":     func(*testing.T) (net.Conn, net.Conn) { return net.Pipe() },
	}
	// An error ends the relay at once, even with an idle peer; an EOF ends it once the peer answers with its own.
	ends := map[string]struct {
		end      func(far, near net.Conn)
		idlePeer bool
	}{
		"close":    {func(far, _ net.Conn) { _ = far.Close() }, false},
		"deadline": {func(_, near net.Conn) { _ = near.SetDeadline(time.Now()) }, true},
	}
	for left, open := range pairs {
		for right, openRight := range pairs {
			for how, end := range ends {
				t.Run(left+"/"+right+"/"+how, func(t *testing.T) {
					t.Parallel()
					far, near := open(t)
					otherFar, otherNear := openRight(t)
					if !end.idlePeer {
						go func() {
							_, _ = io.Copy(io.Discard, otherFar)
							_ = otherFar.Close()
						}()
					}
					done := make(chan struct{})
					go func() {
						Splice(near, otherNear)
						close(done)
					}()
					time.Sleep(10 * time.Millisecond)
					end.end(far, near)
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("Splice still runs 5 s after one side ended")
					}
					_ = otherFar.Close()
					_ = far.Close()
				})
			}
		}
	}
}
