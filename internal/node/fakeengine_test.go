package node

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

// serveDocker plays dockerd: it echoes the session on /_ping and runs no container.
func (c *fakeContainer) serveDocker(t *testing.T, sock string) {
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Errorf("fake dockerd: %v", err)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, c.engine.SessionID) })
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "[]") })
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	c.dockerd = &http.Server{Handler: mux}
	go func(s *http.Server) { _ = s.Serve(ln) }(c.dockerd)
}

func (f *fakeDriver) RuntimeCommand(context.Context, string) (string, []string, error) {
	return "/usr/bin/runsc", []string{"--net-raw"}, nil
}

func (f *fakeDriver) CreateEngine(_ context.Context, s driver.EngineSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "CreateEngine")
	if !f.images[s.Image] {
		if err := f.pullLocked(s.Image); err != nil {
			return "", fmt.Errorf("%w: %w", driver.ErrImageUnavailable, err)
		}
	}
	run, err := os.MkdirTemp("", "fe")
	if err != nil {
		return "", err
	}
	id := randomContainerID()
	f.t.Cleanup(func() {
		f.mu.Lock()
		if c := f.containers[id]; c != nil {
			f.stopLocked(c)
		}
		f.mu.Unlock()
		os.RemoveAll(run)
	})
	f.containers[id] = &fakeContainer{id: id, engine: &s, root: f.t.TempDir(), run: run, files: fileMap(s.InitFiles)}
	return id, nil
}

func (f *fakeDriver) lookupEngine(id string) (*fakeContainer, error) {
	c := f.containers[id]
	if c == nil || c.engine == nil {
		return nil, fmt.Errorf("%w: %s is not an engine", driver.ErrNotFound, id)
	}
	return c, nil
}

func (f *fakeDriver) FindEngine(_ context.Context, node, sessionID string) (driver.EngineState, error) {
	if c := f.engineOf(sessionID); c != nil && c.engine.Node == node {
		f.mu.Lock()
		defer f.mu.Unlock()
		return driver.EngineState{ID: c.id, Running: c.running, WorkspaceShared: !c.old}, nil
	}
	return driver.EngineState{}, fmt.Errorf("%w: no engine for session %s", driver.ErrNotFound, sessionID)
}

func (f *fakeDriver) engineOf(sessionID string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.containers {
		if c.engine != nil && c.engine.SessionID == sessionID {
			return c
		}
	}
	return nil
}

func (f *fakeDriver) StartEngine(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "StartEngine")
	c, err := f.lookupEngine(id)
	if err != nil {
		return err
	}
	if !c.running {
		c.egress = freeAddr(f.t)
		f.runAgent(c, id)
	}
	return nil
}

func (f *fakeDriver) StopEngine(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "StopEngine")
	if f.stopEngineErr != nil {
		return f.stopEngineErr
	}
	c, err := f.lookupEngine(id)
	if err != nil {
		return err
	}
	f.stopLocked(c)
	return nil
}

func (f *fakeDriver) RemoveEngine(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "RemoveEngine")
	c, err := f.lookupEngine(id)
	if err != nil {
		return err
	}
	if err := f.removeErr[c.id]; err != nil {
		return err
	}
	f.stopLocked(c)
	delete(f.containers, c.id)
	return nil
}

func (f *fakeDriver) ListEngines(_ context.Context, node string) ([]driver.OwnedRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.listErr["ListEngines"]; err != nil {
		return nil, err
	}
	var out []driver.OwnedRef
	for _, c := range f.containers {
		if c.engine != nil && c.engine.Node == node {
			out = append(out, driver.OwnedRef{ID: c.id, SessionID: c.engine.SessionID})
		}
	}
	return out, nil
}
