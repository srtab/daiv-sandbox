package docker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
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

// callerBounded names the methods that run as long as their caller's context allows, with the reason.
var callerBounded = map[string]string{
	"ExecRoot":  "runs a command of unknown length",
	"ExecAs":    "runs a command of unknown length",
	"Attach":    "the node bounds each attach",
	"PullImage": "bounded by the pull timeout",
}

// startupOnly names the methods whose failure stops sandboxd, so nothing tells their errors apart.
var startupOnly = map[string]bool{"Runtimes": true, "RuntimeCommand": true, "DaemonName": true, "SelfImage": true, "SelfNetworks": true}

// driverCalls calls every driver.Driver method; returnsInTime fails when one is missing.
func driverCalls(d *Driver, image string) map[string]func(context.Context) error {
	files := []driver.InitFile{{Path: "/f", Mode: 0o644, Content: []byte("x")}}
	return map[string]func(context.Context) error{
		"Runtimes":         func(ctx context.Context) error { _, err := d.Runtimes(ctx); return err },
		"RuntimeCommand":   func(ctx context.Context) error { _, _, err := d.RuntimeCommand(ctx, "runsc"); return err },
		"DaemonName":       func(ctx context.Context) error { _, err := d.DaemonName(ctx); return err },
		"ListNodeServices": func(ctx context.Context) error { _, err := d.ListNodeServices(ctx); return err },
		"EnsureAgent": func(ctx context.Context) error {
			_, err := d.EnsureAgent(ctx, "v1", map[string][]byte{"daiv-agent": []byte("x")})
			return err
		},
		"Create": func(ctx context.Context) error {
			_, err := d.Create(ctx, driver.SandboxSpec{Image: image})
			return err
		},
		"Start":   func(ctx context.Context) error { return d.Start(ctx, "sbx") },
		"Stop":    func(ctx context.Context) error { return d.Stop(ctx, "sbx", time.Second) },
		"Remove":  func(ctx context.Context) error { return d.Remove(ctx, "sbx", true) },
		"Inspect": func(ctx context.Context) error { _, err := d.Inspect(ctx, "hang"); return err },
		"List":    func(ctx context.Context) error { _, err := d.List(ctx, "node-a"); return err },
		"ExecRoot": func(ctx context.Context) error {
			_, _, err := d.ExecRoot(ctx, "sbx", []string{"true"}, nil)
			return err
		},
		"Attach":  func(ctx context.Context) error { _, err := d.Attach(ctx, "sbx"); return err },
		"Pause":   func(ctx context.Context) error { return d.Pause(ctx, "sbx") },
		"Unpause": func(ctx context.Context) error { return d.Unpause(ctx, "sbx") },
		"CreateBrowser": func(ctx context.Context) error {
			_, err := d.CreateBrowser(ctx, driver.BrowserSpec{Image: image})
			return err
		},
		"FindBrowser":   func(ctx context.Context) error { _, err := d.FindBrowser(ctx, "node-a", "s"); return err },
		"StartBrowser":  func(ctx context.Context) error { return d.StartBrowser(ctx, "brw") },
		"StopBrowser":   func(ctx context.Context) error { return d.StopBrowser(ctx, "brw", time.Second) },
		"RemoveBrowser": func(ctx context.Context) error { return d.RemoveBrowser(ctx, "brw") },
		"UpdateBrowser": func(ctx context.Context) error { return d.UpdateBrowser(ctx, "brw", 1<<20, 1, 1) },
		"ExecAs": func(ctx context.Context) error {
			_, _, _, err := d.ExecAs(ctx, "brw", "browser", []string{"true"})
			return err
		},
		"CopyFiles":    func(ctx context.Context) error { return d.CopyFiles(ctx, "sbx", files) },
		"PathExists":   func(ctx context.Context) error { _, err := d.PathExists(ctx, "sbx", "/x"); return err },
		"ImagePresent": func(ctx context.Context) error { _, err := d.ImagePresent(ctx, "hang"); return err },
		"PullImage":    func(ctx context.Context) error { return d.PullImage(ctx, image) },
		"CreateEngine": func(ctx context.Context) error {
			_, err := d.CreateEngine(ctx, driver.EngineSpec{Image: image, Runtime: "runsc", Workspace: "ws"})
			return err
		},
		"FindEngine":      func(ctx context.Context) error { _, err := d.FindEngine(ctx, "node-a", "s"); return err },
		"StartEngine":     func(ctx context.Context) error { return d.StartEngine(ctx, "eng") },
		"StopEngine":      func(ctx context.Context) error { return d.StopEngine(ctx, "eng", time.Second) },
		"RemoveEngine":    func(ctx context.Context) error { return d.RemoveEngine(ctx, "eng") },
		"ListEngines":     func(ctx context.Context) error { _, err := d.ListEngines(ctx, "node-a"); return err },
		"ListBrowsers":    func(ctx context.Context) error { _, err := d.ListBrowsers(ctx, "node-a"); return err },
		"ListWorkspaces":  func(ctx context.Context) error { _, err := d.ListWorkspaces(ctx, "node-a"); return err },
		"RemoveWorkspace": func(ctx context.Context) error { return d.RemoveWorkspace(ctx, "ws") },
		"EnsureDialer": func(ctx context.Context) error {
			_, err := d.EnsureDialer(ctx, driver.DialerSpec{Image: image, Node: "node-a", Network: "bridge"})
			return err
		},
		"AttachDialer": func(ctx context.Context) error { _, err := d.AttachDialer(ctx, "dlr", nil); return err },
		"RemoveDialer": func(ctx context.Context) error { return d.RemoveDialer(ctx, "dlr") },
		"SelfImage":    func(ctx context.Context) error { _, err := d.SelfImage(ctx, "hang"); return err },
		"HostNetworks": func(ctx context.Context) error { _, err := d.HostNetworks(ctx, image); return err },
		"SelfNetworks": func(ctx context.Context) error { _, err := d.SelfNetworks(ctx, "hang"); return err },
	}
}

// returnsInTime fails unless every method of driver.Driver gives up on a daemon that stopped answering.
func returnsInTime(t *testing.T, d *Driver) {
	calls := driverCalls(d, "img")
	methods := reflect.TypeFor[driver.Driver]()
	for i := range methods.NumMethod() {
		name := methods.Method(i).Name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call, ok := calls[name]
			if !ok {
				t.Fatal("add this method to driverCalls")
			}
			ctx := context.Background()
			if callerBounded[name] != "" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			done := make(chan error, 1)
			go func() { done <- call(ctx) }()
			select {
			case err := <-done:
				if err == nil || errors.Is(err, driver.ErrNotFound) {
					t.Fatalf("err = %v on a daemon that never answers", err)
				}
				if !startupOnly[name] && !errors.Is(err, driver.ErrUnavailable) {
					t.Fatalf("err = %v, want ErrUnavailable", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("hung on a daemon that never answers")
			}
		})
	}
}

func TestUnresponsiveDaemonIsUnavailable(t *testing.T) {
	returnsInTime(t, &Driver{
		c: unresponsiveDaemon(t), apiTimeout: 100 * time.Millisecond, callTimeout: 200 * time.Millisecond, pullTimeout: time.Hour,
	})
}

// An error outside the driver's own ones answers 500, which a client does not retry.
func TestEveryDriverErrorIsClassified(t *testing.T) {
	known := []error{driver.ErrNotFound, driver.ErrUnavailable, driver.ErrImageUnavailable}
	for name, answer := range map[string]http.HandlerFunc{
		"500":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"message":"boom"}`, 500) },
		"404":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"message":"No such object"}`, 404) },
		"409":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"message":"conflict"}`, 409) },
		"junk": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
	} {
		srv := httptest.NewServer(answer)
		t.Cleanup(srv.Close)
		c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.45"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		d := &Driver{c: c, apiTimeout: time.Second, callTimeout: time.Second, pullTimeout: time.Second}
		for _, image := range []string{"img", "::not a reference::"} {
			for method, call := range driverCalls(d, image) {
				err := call(context.Background())
				if err != nil && !startupOnly[method] && !slices.ContainsFunc(known, func(k error) bool { return errors.Is(err, k) }) {
					t.Errorf("daemon answers %s: %s(%s) = %v, which is none of the driver's errors", name, method, image, err)
				}
			}
		}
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
		case strings.Contains(p, "/hang/"):
			<-r.Context().Done()
		case strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/json"):
			kind := kindSandbox
			if strings.Contains(p, "/containers/brw") {
				kind = kindBrowser
			}
			if strings.Contains(p, "/containers/eng") {
				kind = kindEngine
			}
			if strings.Contains(p, "/containers/dlr") {
				kind = kindDialer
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
	returnsInTime(t, &Driver{
		c: probeThenHangDaemon(t), apiTimeout: 100 * time.Millisecond, callTimeout: 200 * time.Millisecond, pullTimeout: time.Hour,
	})
}

// A change cut off at the shorter API timeout would fail while the daemon still works on it.
func TestOnlyLookupsUseTheAPITimeout(t *testing.T) {
	lookups := []string{"FindBrowser", "ImagePresent", "Inspect", "List", "ListBrowsers", "ListWorkspaces"}
	d := &Driver{c: probeThenHangDaemon(t), apiTimeout: time.Hour, callTimeout: 100 * time.Millisecond, pullTimeout: 100 * time.Millisecond}
	for name, call := range driverCalls(d, "img") {
		if callerBounded[name] != "" || slices.Contains(lookups, name) {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _ = call(ctx); ctx.Err() != nil {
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
