package node

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

// hostileAgent gives a test the agent side of a link, so it can open whatever streams it likes.
func hostileAgent(t *testing.T, serve func(context.Context, net.Conn)) (*yamux.Session, *link) {
	t.Helper()
	nodeEnd, agentEnd := net.Pipe()
	var ss streamServer
	if serve != nil {
		ss = egressOnly(serve)
	}
	l, err := newLink(nodeEnd, nil, ss, wire.NodeConfig(wire.DefaultKeepAlive, wire.DefaultWriteTimeout))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.close)
	sess, err := wire.ServerSession(agentEnd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess, l
}

func openEgress(t *testing.T, sess *yamux.Session) *yamux.Stream {
	t.Helper()
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteMsg(st, wire.Request{Op: wire.OpEgress}); err != nil {
		t.Fatal(err)
	}
	return st
}

func closedByNode(t *testing.T, st *yamux.Stream) {
	t.Helper()
	_ = st.SetReadDeadline(time.Now().Add(3 * time.Second))
	if n, err := st.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read on the agent side = %d, %v; want io.EOF", n, err)
	}
}

func TestAgentStreamCap(t *testing.T) {
	served := make(chan struct{}, maxAgentStreams+1)
	release := make(chan struct{})
	defer close(release)
	sess, _ := hostileAgent(t, func(ctx context.Context, c net.Conn) {
		served <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	for range maxAgentStreams {
		openEgress(t, sess)
	}
	for i := range maxAgentStreams {
		select {
		case <-served:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d streams served", i, maxAgentStreams)
		}
	}
	closedByNode(t, openEgress(t, sess))
	if len(served) != 0 {
		t.Fatal("a stream over the cap was served")
	}
}

func TestAgentStreamRejected(t *testing.T) {
	served := make(chan struct{}, 4)
	sess, _ := hostileAgent(t, func(context.Context, net.Conn) { served <- struct{}{} })

	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteMsg(st, wire.Request{Op: wire.OpFsLs}); err != nil {
		t.Fatal(err)
	}
	closedByNode(t, st)

	st, err = sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], 1<<20)
	if _, err := st.Write(append(hdr[:], strings.Repeat("x", 2*maxEgressHeader)...)); err != nil {
		t.Fatal(err)
	}
	closedByNode(t, st)

	noProxy, _ := hostileAgent(t, nil)
	closedByNode(t, openEgress(t, noProxy))

	if len(served) != 0 {
		t.Fatalf("%d rejected streams were served", len(served))
	}
}

func TestLinkClosedByStreamFlood(t *testing.T) {
	sess, l := hostileAgent(t, nil)
	for range 2 * maxLinkStreams {
		st, err := sess.OpenStream()
		if err != nil {
			break
		}
		if wire.WriteMsg(st, wire.Request{Op: wire.OpEgress}) != nil {
			break
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for !l.closed() {
		if time.Now().After(deadline) {
			t.Fatal("an agent that never closes its streams kept its link")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLinkClosesWhenAgentStopsAnswering(t *testing.T) {
	nodeEnd, agentEnd := net.Pipe()
	defer agentEnd.Close()
	l, err := newLink(nodeEnd, nil, nil, wire.NodeConfig(50*time.Millisecond, 50*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	deadline := time.Now().Add(2 * time.Second)
	for !l.closed() {
		if time.Now().After(deadline) {
			t.Fatal("link still open after 2s of an unread peer")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
