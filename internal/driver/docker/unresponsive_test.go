package docker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

// fakeDaemon ends its requests' contexts with the test, so a handler can block on them.
func fakeDaemon(t *testing.T, version client.Opt, h http.HandlerFunc) *client.Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, BaseContext: func(net.Listener) context.Context { return t.Context() }}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	c, err := client.NewClientWithOpts(client.WithHost("unix://"+sock), version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// A paused daemon accepts connections and never answers.
func unresponsiveDaemon(t *testing.T) *client.Client {
	return fakeDaemon(t, client.WithAPIVersionNegotiation(), func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
}

func TestUnresponsiveDaemonIsUnavailable(t *testing.T) {
	d := &Driver{c: unresponsiveDaemon(t), apiTimeout: 100 * time.Millisecond, callTimeout: time.Hour}
	calls := map[string]func(context.Context) error{
		"Inspect":        func(ctx context.Context) error { _, err := d.Inspect(ctx, "abc"); return err },
		"Start":          func(ctx context.Context) error { return d.Start(ctx, "abc") },
		"List":           func(ctx context.Context) error { _, err := d.List(ctx, "node-a"); return err },
		"ListBrowsers":   func(ctx context.Context) error { _, err := d.ListBrowsers(ctx, "node-a"); return err },
		"ListWorkspaces": func(ctx context.Context) error { _, err := d.ListWorkspaces(ctx, "node-a"); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- call(context.Background()) }()
			select {
			case err := <-done:
				if !errors.Is(err, driver.ErrUnavailable) {
					t.Fatalf("err = %v, want ErrUnavailable", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("hung on a daemon that never answers")
			}
		})
	}
}

func pullDaemon(t *testing.T, delay time.Duration) *client.Client {
	return fakeDaemon(t, client.WithVersion("1.45"), func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/images/create") {
			http.NotFound(w, r)
			return
		}
		select {
		case <-time.After(delay):
			_, _ = w.Write([]byte(`{"status":"done"}`))
		case <-r.Context().Done():
		}
	})
}

func TestCheckEngineDaemon(t *testing.T) {
	for version, ok := range map[string]bool{"1.42": false, "1.43": true, "1.52": true} {
		c := fakeDaemon(t, client.WithAPIVersionNegotiation(), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Api-Version", version)
		})
		if err := (&Driver{c: c}).CheckEngineDaemon(context.Background()); (err == nil) != ok {
			t.Errorf("API %s: %v", version, err)
		}
	}
	d := &Driver{c: unresponsiveDaemon(t), callTimeout: 100 * time.Millisecond}
	if err := d.CheckEngineDaemon(context.Background()); err == nil {
		t.Error("accepted a daemon that never answers")
	}
}

func TestPullUsesPullTimeout(t *testing.T) {
	d := &Driver{c: pullDaemon(t, 300*time.Millisecond), apiTimeout: time.Second, callTimeout: 50 * time.Millisecond, pullTimeout: 2 * time.Second}
	if err := d.PullImage(context.Background(), "img:latest"); err != nil {
		t.Fatalf("PullImage = %v, want nil: a pull must not use the call timeout", err)
	}
}

func TestPullTimesOut(t *testing.T) {
	d := &Driver{c: pullDaemon(t, time.Hour), apiTimeout: time.Second, callTimeout: time.Hour, pullTimeout: 100 * time.Millisecond}
	start := time.Now()
	err := d.PullImage(context.Background(), "img:latest")
	if !errors.Is(err, driver.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("pull outlived the pull timeout")
	}
}

// probeThenHangDaemon answers the inspect calls a method makes first, then hangs every other request.
func probeThenHangDaemon(t *testing.T) *client.Client {
	return fakeDaemon(t, client.WithVersion("1.45"), func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/json"):
			kind := kindSandbox
			if strings.Contains(p, "/containers/brw") {
				kind = kindBrowser
			}
			_, _ = w.Write([]byte(`{"Id":"abc","Config":{"Labels":{"` + labelKind + `":"` + kind + `"}},"State":{"Running":true}}`))
		case strings.Contains(p, "/images/") && strings.HasSuffix(p, "/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:abc"}`))
		default:
			<-r.Context().Done()
		}
	})
}

func TestHungDockerCallIsBoundedByCallTimeout(t *testing.T) {
	d := &Driver{
		c: probeThenHangDaemon(t), apiTimeout: time.Hour, callTimeout: 100 * time.Millisecond, pullTimeout: time.Hour,
	}
	files := []driver.InitFile{{Path: "/f", Mode: 0o644, Content: []byte("x")}}
	calls := map[string]func(context.Context) error{
		"EnsureAgent": func(ctx context.Context) error {
			_, err := d.EnsureAgent(ctx, "v1", map[string][]byte{"daiv-agent": []byte("x")})
			return err
		},
		"Create": func(ctx context.Context) error {
			_, err := d.Create(ctx, driver.SandboxSpec{Image: "img"})
			return err
		},
		"Start":   func(ctx context.Context) error { return d.Start(ctx, "sbx") },
		"Stop":    func(ctx context.Context) error { return d.Stop(ctx, "sbx", time.Second) },
		"Pause":   func(ctx context.Context) error { return d.Pause(ctx, "sbx") },
		"Unpause": func(ctx context.Context) error { return d.Unpause(ctx, "sbx") },
		"Remove":  func(ctx context.Context) error { return d.Remove(ctx, "sbx", true) },
		"CreateBrowser": func(ctx context.Context) error {
			_, err := d.CreateBrowser(ctx, driver.BrowserSpec{Image: "img"})
			return err
		},
		"StartBrowser":    func(ctx context.Context) error { return d.StartBrowser(ctx, "brw") },
		"StopBrowser":     func(ctx context.Context) error { return d.StopBrowser(ctx, "brw", time.Second) },
		"RemoveBrowser":   func(ctx context.Context) error { return d.RemoveBrowser(ctx, "brw") },
		"UpdateBrowser":   func(ctx context.Context) error { return d.UpdateBrowser(ctx, "brw", 1<<20, 1, 1) },
		"CopyFiles":       func(ctx context.Context) error { return d.CopyFiles(ctx, "sbx", files) },
		"PathExists":      func(ctx context.Context) error { _, err := d.PathExists(ctx, "sbx", "/x"); return err },
		"RemoveWorkspace": func(ctx context.Context) error { return d.RemoveWorkspace(ctx, "ws") },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- call(context.Background()) }()
			select {
			case err := <-done:
				if !errors.Is(err, driver.ErrUnavailable) {
					t.Fatalf("err = %v, want ErrUnavailable", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("not bounded by the call timeout")
			}
		})
	}
}

func TestZeroTimeoutsFallBackToDefaults(t *testing.T) {
	d := &Driver{}
	ctx, cancel := d.callCtx(context.Background())
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("zero callTimeout expired immediately: %v", err)
	}
	if dl, _ := ctx.Deadline(); time.Until(dl) < 30*time.Second {
		t.Errorf("deadline in %v, want about %v", time.Until(dl), defaultCallTimeout)
	}
}
