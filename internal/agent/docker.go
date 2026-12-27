package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	DockerSocketName = "docker.sock"

	portsRetryMin = 100 * time.Millisecond
	portsRetryMax = 2 * time.Second
	portsSyncWait = 5 * time.Second
	maxPorts      = 128
)

var loopbackHosts = []string{"127.0.0.1", "::1"}

func (a *Agent) acceptDocker(ctx context.Context, ln net.Listener) {
	accept(ctx, ln, a.dockerSlots, true, func(c net.Conn) {
		a.forward(ctx, &dockerConn{Conn: c, ctx: ctx, a: a}, wire.OpDocker, nil)
	})
}

// forward joins c to a stream the node serves.
func (a *Agent) forward(ctx context.Context, c net.Conn, op wire.Op, args any) {
	defer c.Close()
	sess := a.newestAttach()
	if sess == nil {
		return
	}
	st, err := wire.Open(ctx, sess, op, args)
	if err != nil {
		return
	}
	wire.Splice(c, wire.NewDuplex(st))
}

var (
	portsRequest   = regexp.MustCompile(`^POST ((?:/v[0-9.]+)?/(?:containers|networks)/[\w.-]+)/(start|restart|connect|disconnect)[ ?]`)
	upgradeRequest = regexp.MustCompile(`(?i)^POST [^\r\n]*\r\n(?:[^\r\n]+\r\n)*upgrade:`)
)

// dockerConn is a Docker client's connection. It refuses to start a container whose port is taken in the sandbox, and
// holds the reply to a request that changes published ports until they are open.
type dockerConn struct {
	net.Conn
	ctx  context.Context
	a    *Agent
	raw  bool
	hold atomic.Bool
}

func (c *dockerConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n == 0 || c.raw {
		return n, err
	}
	req := portsRequest.FindSubmatch(p[:n])
	if req == nil {
		c.raw = upgradeRequest.Match(p[:n])
		return n, err
	}
	if string(req[2]) == "start" {
		publishes, conflict := c.a.checkPorts(c.ctx, string(req[1]))
		if conflict != nil {
			c.refuse(conflict)
			return 0, io.EOF
		}
		if !publishes {
			return n, err
		}
	}
	c.hold.Store(true)
	return n, err
}

func (c *dockerConn) Write(p []byte) (int, error) {
	if c.hold.CompareAndSwap(true, false) {
		c.a.ports.sync(c.ctx)
	}
	return c.Conn.Write(p)
}

func (c *dockerConn) CloseWrite() error { return c.Conn.(*net.UnixConn).CloseWrite() }

func (c *dockerConn) refuse(err error) {
	body, _ := json.Marshal(map[string]string{"message": "Ports are not available: " + err.Error()})
	_, _ = fmt.Fprintf(c.Conn, "HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\n"+
		"Content-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
}

type containerInfo struct {
	State      struct{ Running bool }
	HostConfig struct {
		AutoRemove      bool
		NetworkMode     string
		PublishAllPorts bool
		PortBindings    map[string][]struct{ HostPort string }
	}
}

// checkPorts reports whether the container may publish ports, and why one that it asks for cannot open on localhost.
// When the engine does not say, it may.
func (a *Agent) checkPorts(ctx context.Context, container string) (publishes bool, conflict error) {
	var c containerInfo
	if err := a.askEngine(ctx, "GET", container+"/json", &c); err != nil {
		return true, nil //nolint:nilerr // the engine reports what is wrong when the container starts
	}
	for _, port := range c.wantedPorts() {
		if err := a.portTaken(port); err != nil {
			if c.HostConfig.AutoRemove {
				// As dockerd does when a start fails: the docker CLI waits for it.
				_ = a.askEngine(ctx, "DELETE", container, nil)
			}
			return true, err
		}
	}
	return c.HostConfig.PublishAllPorts || len(c.HostConfig.PortBindings) > 0, nil
}

func (a *Agent) portTaken(port string) error {
	if a.ports.holds(net.JoinHostPort(loopbackHosts[0], port)) {
		return nil
	}
	// gVisor lets one address be bound while another socket listens on all of them, and the other way round.
	for _, host := range []string{loopbackHosts[0], ""} {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
		if errors.Is(err, syscall.EADDRINUSE) {
			return err
		}
		if err == nil {
			ln.Close()
		}
	}
	return nil
}

func (c *containerInfo) wantedPorts() (ports []string) {
	if c.State.Running || c.HostConfig.NetworkMode == "host" || c.HostConfig.NetworkMode == "none" {
		return nil
	}
	for port, bindings := range c.HostConfig.PortBindings {
		for _, b := range bindings {
			// Of a range, or without a port, the engine picks one.
			if n, err := strconv.Atoi(b.HostPort); err == nil && n > 0 && strings.HasSuffix(port, "/tcp") {
				ports = append(ports, b.HostPort)
			}
		}
	}
	return ports
}

func (a *Agent) askEngine(ctx context.Context, method, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout) //nolint:gocritic // ending early only skips the port check
	defer cancel()
	sess := a.newestAttach()
	if sess == nil {
		return net.ErrClosed
	}
	st, err := wire.Open(ctx, sess, wire.OpDocker, nil)
	if err != nil {
		return err
	}
	defer st.Close()
	defer context.AfterFunc(ctx, func() { _ = st.SetDeadline(time.Now()) })()
	return engineCall(wire.NewDuplex(st), method, path, out)
}

// forwardPorts listens on localhost for every port the engine's containers publish.
func (a *Agent) forwardPorts(ctx context.Context) {
	f := a.ports
	go f.retry(ctx)
	defer f.apply(ctx, wire.DockerPorts{})
	for delay := portsRetryMin; ctx.Err() == nil; delay = min(2*delay, portsRetryMax) {
		if sess := a.newestAttach(); sess != nil && f.follow(ctx, sess) {
			delay = portsRetryMin
		}
		sleep(ctx, delay)
	}
}

type portForwards struct {
	a *Agent

	mu      sync.Mutex
	want    []int
	open    map[string]net.Listener
	failed  map[string]bool
	stream  *wire.Duplex // nil when none reports the ports
	asked   uint64
	applied uint64
	changed chan struct{} // closed, and replaced, when applied or stream changes
}

// follow applies port updates until the stream ends; it reports whether it applied any.
func (f *portForwards) follow(ctx context.Context, sess *yamux.Session) (applied bool) {
	st, err := wire.Open(ctx, sess, wire.OpDockerPorts, nil)
	if err != nil {
		return false
	}
	defer st.Close()
	defer context.AfterFunc(ctx, func() { _ = st.SetDeadline(time.Now()) })()
	d := wire.NewDuplex(st)
	f.use(d)
	defer f.use(nil)
	for {
		var u wire.DockerPorts
		if err := wire.ReadMsg(d, &u); err != nil {
			return applied
		}
		f.apply(ctx, u)
		applied = true
	}
}

func (f *portForwards) use(d *wire.Duplex) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stream = d
	f.signal()
}

func (f *portForwards) signal() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// sync waits, for a limited time, until the ports the engine publishes now are open.
func (f *portForwards) sync(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, portsSyncWait) //nolint:gocritic // ending early only sends the reply before the ports open
	defer cancel()
	f.mu.Lock()
	defer f.mu.Unlock()
	var d *wire.Duplex
	var seq uint64
	for ctx.Err() == nil {
		if f.stream != nil && f.stream != d {
			d = f.stream
			f.asked++
			seq = f.asked
			_ = wire.WriteMsg(d, wire.DockerPortsSync{Seq: seq})
		}
		if d != nil && f.stream == d && f.applied >= seq {
			return
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		f.mu.Lock()
	}
}

func (f *portForwards) holds(addr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.open[addr] != nil
}

func (f *portForwards) apply(ctx context.Context, u wire.DockerPorts) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.want, f.applied = u.Ports, u.Seq
	f.listen(ctx)
	f.signal()
}

// retry opens a port once whatever held it lets go.
func (f *portForwards) retry(ctx context.Context) {
	t := time.NewTicker(portsRetryMax) //nolint:gocritic // a warped clock only changes the retry pace
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		f.mu.Lock()
		if ctx.Err() == nil && len(f.failed) > 0 {
			f.listen(ctx)
		}
		f.mu.Unlock()
	}
}

// listen makes the open listeners match the wanted ports; the caller holds mu.
func (f *portForwards) listen(ctx context.Context) {
	want := map[string]int{}
	for _, p := range f.want {
		if p > 0 && p <= 65535 && len(want) < maxPorts*len(loopbackHosts) {
			for _, host := range loopbackHosts {
				want[net.JoinHostPort(host, strconv.Itoa(p))] = p
			}
		}
	}
	for addr, ln := range f.open {
		if want[addr] == 0 {
			ln.Close()
			delete(f.open, addr)
		}
	}
	failed := map[string]bool{}
	for addr, port := range want {
		if f.open[addr] != nil {
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			if !f.failed[addr] {
				log.Printf("a published port is not reachable on localhost: %v", err)
			}
			failed[addr] = true
			continue
		}
		f.open[addr] = ln
		go accept(ctx, ln, f.a.portSlots, true, func(c net.Conn) {
			f.a.forward(ctx, c, wire.OpDockerDial, wire.DialArgs{Port: port})
		})
	}
	f.failed = failed
}
