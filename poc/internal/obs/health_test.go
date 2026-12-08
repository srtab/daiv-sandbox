package obs_test

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

func TestHealthcheckHTTP(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()

	if got := obs.HealthcheckHTTP(srv.URL, time.Second); got != 0 {
		t.Fatalf("200: got %d, want 0", got)
	}
	status = http.StatusServiceUnavailable
	if got := obs.HealthcheckHTTP(srv.URL, time.Second); got != 1 {
		t.Fatalf("503: got %d, want 1", got)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if got := obs.HealthcheckHTTP(closed.URL, time.Second); got != 1 {
		t.Fatalf("refused: got %d, want 1", got)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer slow.Close()
	start := time.Now()
	if got := obs.HealthcheckHTTP(slow.URL, 100*time.Millisecond); got != 1 {
		t.Fatalf("stalled: got %d, want 1", got)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("stalled check took %s", time.Since(start))
	}
}

func TestHealthcheckUnix(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if got := obs.HealthcheckUnix(sock, time.Second); got != 0 {
		t.Fatalf("listening: got %d, want 0", got)
	}
	if got := obs.HealthcheckUnix(filepath.Join(t.TempDir(), "missing.sock"), time.Second); got != 1 {
		t.Fatalf("missing: got %d, want 1", got)
	}
}

func TestSetDrain(t *testing.T) {
	var method, path, key string
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, key = r.Method, r.URL.Path, r.Header.Get("X-API-Key")
		w.WriteHeader(status)
	}))
	defer srv.Close()

	if got := obs.SetDrain(srv.URL, "secret", true, time.Second); got != 0 {
		t.Fatalf("on: got %d, want 0", got)
	}
	if method != "POST" || path != "/-/node/drain" || key != "secret" {
		t.Fatalf("on sent %s %s key=%q", method, path, key)
	}
	if got := obs.SetDrain(srv.URL, "secret", false, time.Second); got != 0 || method != "DELETE" {
		t.Fatalf("off: got %d via %s", got, method)
	}
	status = http.StatusForbidden
	if got := obs.SetDrain(srv.URL, "bad", true, time.Second); got != 1 {
		t.Fatalf("403: got %d, want 1", got)
	}
	srv.Close()
	if got := obs.SetDrain(srv.URL, "secret", true, time.Second); got != 1 {
		t.Fatalf("refused: got %d, want 1", got)
	}
}

func TestNodeStatus(t *testing.T) {
	var path, key string
	status, body := http.StatusOK, `{"node":"n","sessions":3,"goroutines":9,"draining":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, key = r.URL.Path, r.Header.Get("X-API-Key")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	var out bytes.Buffer
	if got := obs.NodeStatus(srv.URL, &out, time.Second); got != 0 || out.String() != "draining=true sessions=3\n" {
		t.Fatalf("got %d %q", got, out.String())
	}
	if path != "/-/node/" || key != "" {
		t.Fatalf("sent %s key=%q", path, key)
	}
	for _, tc := range []struct {
		status int
		body   string
	}{{http.StatusServiceUnavailable, `{"detail":"Docker client is not responding"}`}, {http.StatusOK, "nope"}, {http.StatusOK, `{"node":"n"}`}} {
		status, body = tc.status, tc.body
		out.Reset()
		if got := obs.NodeStatus(srv.URL, &out, time.Second); got != 1 || out.Len() != 0 {
			t.Fatalf("%d %s: got %d %q, want 1 and no output", tc.status, tc.body, got, out.String())
		}
	}
	srv.Close()
	if got := obs.NodeStatus(srv.URL, &out, time.Second); got != 1 || out.Len() != 0 {
		t.Fatalf("refused: got %d %q", got, out.String())
	}
}
