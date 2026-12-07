package docker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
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
	d := &Driver{c: unresponsiveDaemon(t), apiTimeout: 100 * time.Millisecond}
	calls := map[string]func(context.Context) error{
		"Inspect": func(ctx context.Context) error { _, err := d.Inspect(ctx, "abc"); return err },
		"Start":   func(ctx context.Context) error { return d.Start(ctx, "abc") },
		"List":    func(ctx context.Context) error { _, err := d.List(ctx, "node-a"); return err },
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
