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

	"github.com/srtab/daiv-sandbox/poc/internal/driver"
)

// A paused daemon accepts connections and never answers.
func unresponsiveDaemon(t *testing.T) *client.Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release })}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	c, err := client.NewClientWithOpts(client.WithHost("unix://"+sock), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestUnresponsiveDaemonIsUnavailable(t *testing.T) {
	d := &Driver{
		c: unresponsiveDaemon(t), apiTimeout: 100 * time.Millisecond,
		callTimeout: 100 * time.Millisecond, pullTimeout: time.Hour,
	}
	files := []driver.InitFile{{Path: "/f", Mode: 0o644, Content: []byte("x")}}
	calls := map[string]func(context.Context) error{
		"Inspect": func(ctx context.Context) error { _, err := d.Inspect(ctx, "abc"); return err },
		"Start":   func(ctx context.Context) error { return d.Start(ctx, "abc") },
		"List":    func(ctx context.Context) error { _, err := d.List(ctx, "node-a"); return err },
		"Create": func(ctx context.Context) error {
			_, err := d.Create(ctx, driver.SandboxSpec{Image: "img"})
			return err
		},
		"Stop":    func(ctx context.Context) error { return d.Stop(ctx, "abc", time.Second) },
		"Pause":   func(ctx context.Context) error { return d.Pause(ctx, "abc") },
		"Unpause": func(ctx context.Context) error { return d.Unpause(ctx, "abc") },
		"Remove":  func(ctx context.Context) error { return d.Remove(ctx, "abc", true) },
		"CreateBrowser": func(ctx context.Context) error {
			_, err := d.CreateBrowser(ctx, driver.BrowserSpec{Image: "img"})
			return err
		},
		"StartBrowser":  func(ctx context.Context) error { return d.StartBrowser(ctx, "abc") },
		"StopBrowser":   func(ctx context.Context) error { return d.StopBrowser(ctx, "abc", time.Second) },
		"RemoveBrowser": func(ctx context.Context) error { return d.RemoveBrowser(ctx, "abc") },
		"UpdateBrowser": func(ctx context.Context) error { return d.UpdateBrowser(ctx, "abc", 1<<20, 1) },
		"CopyFiles":     func(ctx context.Context) error { return d.CopyFiles(ctx, "abc", files) },
		"EnsureAgent": func(ctx context.Context) error {
			_, err := d.EnsureAgent(ctx, "v1", map[string][]byte{"daiv-agent": []byte("x")})
			return err
		},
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
				t.Fatal("hung on a daemon that never answers")
			}
		})
	}
}

func pullDaemon(t *testing.T, delay time.Duration) *client.Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/images/create") {
			http.NotFound(w, r)
			return
		}
		select {
		case <-time.After(delay):
			_, _ = w.Write([]byte(`{"status":"done"}`))
		case <-done:
		case <-r.Context().Done():
		}
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(done)
		srv.Close()
	})
	c, err := client.NewClientWithOpts(client.WithHost("unix://"+sock), client.WithVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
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
