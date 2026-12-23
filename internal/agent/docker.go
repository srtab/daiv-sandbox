package agent

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	DockerSocketName = "docker.sock"

	portsRetryMin = 100 * time.Millisecond
	portsRetryMax = 2 * time.Second
	maxPorts      = 128
)

func listenDocker(dir string) (net.Listener, error) {
	sock := filepath.Join(dir, DockerSocketName)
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

func (a *Agent) acceptDocker(ctx context.Context, ln net.Listener) {
	a.acceptForward(ctx, ln, wire.OpDocker, nil)
}

// acceptForward joins each connection to a stream the node serves, until ln closes.
func (a *Agent) acceptForward(ctx context.Context, ln net.Listener, op string, args any) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("accept %s: %v", op, err)
			pause(ctx)
			continue
		}
		select {
		case a.dockerSlots <- struct{}{}:
			go func() {
				defer func() { <-a.dockerSlots }()
				a.forward(ctx, c, op, args)
			}()
		default:
			c.Close()
		}
	}
}

func (a *Agent) forward(ctx context.Context, c net.Conn, op string, args any) {
	defer c.Close()
	sess := a.newestAttach()
	if sess == nil {
		return
	}
	st, err := wire.Open(ctx, sess, op, args)
	if err != nil {
		return
	}
	wire.Splice(c, st)
}

// forwardPorts listens on localhost for every port the engine's containers publish.
func (a *Agent) forwardPorts(ctx context.Context) {
	f := &portForwards{a: a, open: map[int][]net.Listener{}}
	defer f.set(ctx, nil)
	for delay := portsRetryMin; ctx.Err() == nil; delay = min(2*delay, portsRetryMax) {
		if sess := a.newestAttach(); sess != nil && f.follow(ctx, sess) {
			delay = portsRetryMin
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

type portForwards struct {
	a    *Agent
	open map[int][]net.Listener
}

// follow applies port updates until the stream ends; it reports whether it applied any.
func (f *portForwards) follow(ctx context.Context, sess *yamux.Session) (applied bool) {
	st, err := wire.Open(ctx, sess, wire.OpDockerPorts, nil)
	if err != nil {
		return false
	}
	defer st.Close()
	defer context.AfterFunc(ctx, func() { _ = st.SetDeadline(time.Now()) })()
	for {
		var u wire.DockerPorts
		if err := wire.ReadMsg(st, &u); err != nil {
			return applied
		}
		f.set(ctx, u.Ports)
		applied = true
	}
}

func (f *portForwards) set(ctx context.Context, ports []int) {
	want := map[int]bool{}
	for _, p := range ports {
		if p > 0 && p <= 65535 && len(want) < maxPorts {
			want[p] = true
		}
	}
	for p, lns := range f.open {
		if !want[p] {
			for _, ln := range lns {
				ln.Close()
			}
			delete(f.open, p)
		}
	}
	for p := range want {
		if f.open[p] == nil {
			f.listen(ctx, p)
		}
	}
}

func (f *portForwards) listen(ctx context.Context, port int) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			if host == "127.0.0.1" {
				log.Printf("published port %d is not reachable on localhost: %v", port, err)
			}
			continue
		}
		f.open[port] = append(f.open[port], ln)
		go f.a.acceptForward(ctx, ln, wire.OpDockerDial, wire.DialArgs{Port: port})
	}
}
