package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/textproto"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	engineStartWait = 60 * time.Second
	engineRetry     = 100 * time.Millisecond
	engineTimeout   = 30 * time.Second
	maxContainers   = 16 << 20

	listPath = "/containers/json"
	// {"type":["container","network"],"event":["start","die","connect","disconnect"]}
	eventsPath = "/events?filters=%7B%22type%22%3A%5B%22container%22%2C%22network%22%5D%2C" +
		"%22event%22%3A%5B%22start%22%2C%22die%22%2C%22connect%22%2C%22disconnect%22%5D%7D"
)

// A killed engine leaves these behind, and dockerd refuses to start when the pid is taken again.
var enginePidFiles = []string{"/var/run/docker.pid", "/run/docker/containerd/containerd.pid"}

// runEngine runs dockerd until it exits, and reaps the orphans its containers leave to PID 1; nothing else in
// engine mode may wait for children. When ctx ends it asks dockerd to stop.
func runEngine(ctx context.Context, argv []string) error {
	for _, f := range enginePidFiles {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := installRunc(EngineCADir, runcDir); err != nil {
		log.Printf("the engine's containers will not trust the egress CA: %v", err)
	}
	if err := trustOwnSystem("/", EngineCADir); err != nil {
		log.Printf("git sources of the engine's builds may not trust the egress CA: %v", err)
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	p, err := os.StartProcess(bin, argv, &os.ProcAttr{Env: os.Environ(), Files: []*os.File{nil, os.Stdout, os.Stderr}})
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = syscall.Kill(p.Pid, syscall.SIGTERM) })()
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
		case err != nil:
			return fmt.Errorf("wait for the engine: %w", err)
		case pid == p.Pid && ctx.Err() != nil:
			return nil
		case pid == p.Pid:
			return fmt.Errorf("the engine exited with status %d (signal %d)", ws.ExitStatus(), ws.Signal())
		}
	}
}

// dialEngine waits for dockerd to listen, so the first Docker command of a session does not fail while it starts.
func (a *Agent) dialEngine(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, engineStartWait)
	defer cancel()
	for {
		c, err := (&net.Dialer{}).DialContext(ctx, "unix", a.cfg.EngineSocket)
		if err == nil || !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return c, err
		}
		t := time.NewTimer(engineRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
	}
}

func (a *Agent) engineDocker(_ json.RawMessage, st net.Conn) {
	c, err := a.dialEngine(context.Background())
	if err != nil {
		_ = wire.Reply(st, nil, &wire.RemoteError{Code: wire.CodeRefused, Message: err.Error()})
		return
	}
	if err := wire.Reply(st, nil, nil); err != nil {
		c.Close()
		return
	}
	wire.Splice(wire.NewDuplex(st), c)
}

// enginePorts sends the published TCP ports at once, after every change and on request, until the stream ends.
func (a *Agent) enginePorts(_ json.RawMessage, st net.Conn) {
	if err := wire.Reply(st, nil, nil); err != nil {
		return
	}
	d := wire.NewDuplex(st)
	defer func() { _ = d.SetDeadline(time.Now()) }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake := make(chan struct{}, 1)
	notify := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	var asked atomic.Uint64
	go func() {
		defer cancel()
		for {
			var s wire.DockerPortsSync
			if err := wire.ReadMsg(d, &s); err != nil {
				return
			}
			asked.Store(s.Seq)
			notify()
		}
	}()
	go func() {
		for ctx.Err() == nil {
			_ = a.followContainers(ctx, notify)
			pause(ctx)
		}
	}()
	var sent wire.DockerPorts
	for first := true; ; {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		u := wire.DockerPorts{Seq: asked.Load()}
		var err error
		if u.Ports, err = a.publishedPorts(ctx); err != nil {
			pause(ctx)
			notify()
			continue
		}
		if !first && u.Seq == sent.Seq && slices.Equal(u.Ports, sent.Ports) {
			continue
		}
		if err := wire.WriteMsg(d, u); err != nil {
			return
		}
		sent, first = u, false
	}
}

// followContainers subscribes before its first call to changed, so no container started in between is missed.
func (a *Agent) followContainers(ctx context.Context, changed func()) error {
	body, done, err := a.engineGet(ctx, eventsPath, 0)
	if err != nil {
		return err
	}
	defer done()
	dec := json.NewDecoder(body)
	for {
		changed()
		var event json.RawMessage
		if err := dec.Decode(&event); err != nil {
			return err
		}
	}
}

func (a *Agent) publishedPorts(ctx context.Context) ([]int, error) {
	body, done, err := a.engineGet(ctx, listPath, engineTimeout)
	if err != nil {
		return nil, err
	}
	defer done()
	var containers []struct {
		Ports []struct {
			PublicPort int
			Type       string
		}
	}
	if err := json.NewDecoder(io.LimitReader(body, maxContainers)).Decode(&containers); err != nil {
		return nil, err
	}
	ports := []int{}
	for _, c := range containers {
		for _, p := range c.Ports {
			if p.PublicPort > 0 && p.Type == "tcp" {
				ports = append(ports, p.PublicPort)
			}
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

// engineGet speaks HTTP/1.0, whose bodies are never chunked. Not net/http: it would bloat the agent binary.
func (a *Agent) engineGet(ctx context.Context, path string, timeout time.Duration) (io.Reader, func(), error) {
	c, err := a.dialEngine(ctx)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	done := func() {
		stop()
		c.Close()
	}
	if timeout > 0 {
		_ = c.SetDeadline(time.Now().Add(timeout))
	}
	br := bufio.NewReader(c)
	if err := engineRequest(c, br, "GET", path); err != nil {
		done()
		return nil, nil, err
	}
	return br, done, nil
}

func engineRequest(c io.Writer, br *bufio.Reader, method, path string) error {
	if _, err := fmt.Fprintf(c, "%s %s HTTP/1.0\r\nHost: docker\r\n\r\n", method, path); err != nil {
		return err
	}
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		return err
	}
	if f := strings.Fields(line); len(f) < 2 || !strings.HasPrefix(f[1], "2") {
		return fmt.Errorf("the engine answered %q", line)
	}
	_, err = tp.ReadMIMEHeader()
	return err
}
