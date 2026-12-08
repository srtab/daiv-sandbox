package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	clientKey = "client-secret"
	nodeKey   = "node-secret"
	hexID     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type fakeNode struct {
	*httptest.Server
	name     string
	sessions atomic.Int64
	creates  atomic.Int64
	polls    atomic.Int64
	status   atomic.Int64
	mu       sync.Mutex
	keys     []string
}

func newFakeNode(t *testing.T, name string, sessions int) *fakeNode {
	t.Helper()
	n := &fakeNode{name: name}
	n.sessions.Store(int64(sessions))
	n.status.Store(http.StatusOK)
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		n.keys = append(n.keys, r.Header.Get("X-API-Key"))
		n.mu.Unlock()
		switch {
		case r.URL.Path == "/-/node/":
			n.polls.Add(1)
			if code := int(n.status.Load()); code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			fmt.Fprintf(w, `{"node":%q,"sessions":%d}`, name, n.sessions.Load())
		case r.Method == http.MethodPost && r.URL.Path == "/session/":
			n.creates.Add(1)
			fmt.Fprintf(w, `{"session_id":"%s.%s"}`, name, hexID)
		case strings.HasSuffix(r.URL.Path, "/seed/"):
			nn, _ := io.Copy(io.Discard, r.Body)
			fmt.Fprintf(w, `{"bytes":%d}`, nn)
		case strings.HasSuffix(r.URL.Path, "/browser/cdp"):
			echoWebSocket(w, r)
		default:
			fmt.Fprintf(w, `{"node":%q,"path":%q}`, name, r.URL.Path)
		}
	}))
	t.Cleanup(n.Close)
	return n
}

func newRouter(t *testing.T, nodes ...*fakeNode) *httptest.Server {
	t.Helper()
	return newRouterTTL(t, time.Millisecond, nodes...)
}

func newRouterTTL(t *testing.T, ttl time.Duration, nodes ...*fakeNode) *httptest.Server {
	t.Helper()
	cfg := Config{Nodes: map[string]*url.URL{}, ClientKey: clientKey, NodeKey: nodeKey, StatusTTL: ttl}
	for _, n := range nodes {
		u, _ := url.Parse(n.URL)
		cfg.Nodes[n.name] = u
	}
	srv := httptest.NewServer(NewHandler(cfg))
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, method, u string, body io.Reader, key string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, u, body)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPlacementFewestSessions(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 3), newFakeNode(t, "node-b", 1)
	r := newRouter(t, a, b)
	code, body := do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
	if code != 200 || !strings.Contains(body, "node-b."+hexID) {
		t.Fatalf("got %d %s", code, body)
	}
	if a.creates.Load() != 0 || b.creates.Load() != 1 {
		t.Fatalf("creates a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
}

func TestPlacementTieBreaksByName(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 2), newFakeNode(t, "node-b", 2)
	r := newRouter(t, b, a)
	do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
	if a.creates.Load() != 1 {
		t.Fatalf("a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
}

func TestRouteBySessionID(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 0)
	r := newRouter(t, a, b)
	code, body := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey)
	if code != 200 || !strings.Contains(body, `"node-a"`) {
		t.Fatalf("got %d %s", code, body)
	}
	for _, id := range []string{"node-z." + hexID, "garbage"} {
		code, body = do(t, "GET", r.URL+"/session/"+id+"/", nil, clientKey)
		if code != 404 || !strings.Contains(body, "Session not found or already closed") {
			t.Fatalf("%s: got %d %s", id, code, body)
		}
		code, _ = do(t, "DELETE", r.URL+"/session/"+id+"/", nil, clientKey)
		if code != 204 {
			t.Fatalf("%s: delete got %d", id, code)
		}
	}
}

func TestNodeDown503(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 5), newFakeNode(t, "node-b", 0)
	r := newRouter(t, a, b)
	b.Close()
	code, body := do(t, "GET", r.URL+"/session/node-b."+hexID+"/", nil, clientKey)
	if code != 503 || !strings.Contains(body, "could not be reached") {
		t.Fatalf("got %d %s", code, body)
	}
	code, body = do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
	if code != 200 || !strings.Contains(body, "node-a.") {
		t.Fatalf("create got %d %s", code, body)
	}
}

func TestNoHealthyNode503(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	a.Close()
	for _, p := range []string{"/-/health/", "/-/version/", "/-/capabilities/"} {
		code, body := do(t, "GET", r.URL+p, nil, "")
		if code != 503 || !strings.Contains(body, "No sandbox node is available") {
			t.Fatalf("%s: got %d %s", p, code, body)
		}
	}
	code, _ := do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
	if code != 503 {
		t.Fatalf("create got %d", code)
	}
}

func TestKeySwap(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	for key, want := range map[string]string{"": "API Key header is missing", "wrong": "Invalid API Key"} {
		code, body := do(t, "POST", r.URL+"/session/", nil, key)
		var d struct{ Detail string }
		_ = json.Unmarshal([]byte(body), &d)
		if code != 403 || d.Detail != want {
			t.Fatalf("key %q: got %d %s", key, code, body)
		}
	}
	if code, _ := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey); code != 200 {
		t.Fatalf("got %d", code)
	}
	if code, _ := do(t, "GET", r.URL+"/-/health/", nil, ""); code != 200 {
		t.Fatalf("health got %d", code)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.keys) == 0 {
		t.Fatal("node saw nothing")
	}
	for _, k := range a.keys {
		if k != nodeKey {
			t.Fatalf("node saw key %q", k)
		}
	}
}

type genReader struct{ left int64 }

func (g *genReader) Read(p []byte) (int, error) {
	if g.left <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > g.left {
		n = g.left
	}
	g.left -= n
	return int(n), nil
}

func TestStreamsUpload(t *testing.T) {
	const size = 100 << 20
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	do(t, "GET", r.URL+"/-/health/", nil, "")

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()

	code, body := do(t, "POST", r.URL+"/session/node-a."+hexID+"/seed/", &genReader{left: size}, clientKey)
	close(stop)
	<-done
	if code != 200 || !strings.Contains(body, fmt.Sprintf(`"bytes":%d`, size)) {
		t.Fatalf("got %d %s", code, body)
	}
	if growth := int64(peak.Load()) - int64(base.HeapAlloc); growth > 16<<20 {
		t.Fatalf("heap grew %d MiB", growth>>20)
	}
}

func TestStatusPolledOncePerTTL(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 0)
	r := newRouterTTL(t, time.Minute, a, b)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(t, "GET", r.URL+"/-/health/", nil, "")
		}()
	}
	wg.Wait()
	for range 5 {
		do(t, "GET", r.URL+"/-/health/", nil, "")
	}
	if a.polls.Load() != 1 || b.polls.Load() != 1 {
		t.Fatalf("polls a=%d b=%d, want 1 each", a.polls.Load(), b.polls.Load())
	}
}

func TestFailedPollKeepsNodeUnhealthyForTTL(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 9)
	a.status.Store(http.StatusForbidden)
	r := newRouterTTL(t, time.Minute, a, b)
	for range 3 {
		do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
	}
	a.status.Store(http.StatusOK)
	do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
	if a.creates.Load() != 0 || b.creates.Load() != 4 {
		t.Fatalf("creates a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
	if a.polls.Load() != 1 {
		t.Fatalf("a polled %d times within TTL", a.polls.Load())
	}
}

func TestConcurrentCreatesSpread(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 0)
	r := newRouterTTL(t, time.Minute, a, b)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
		}()
	}
	wg.Wait()
	ca, cb := a.creates.Load(), b.creates.Load()
	if ca+cb != 20 || ca < 9 || ca > 11 {
		t.Fatalf("creates a=%d b=%d", ca, cb)
	}
}

// echoWebSocket upgrades only a request carrying the node key, then echoes every message.
func echoWebSocket(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != nodeKey {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	for {
		typ, msg, err := c.Read(context.Background())
		if err != nil || c.Write(context.Background(), typ, msg) != nil {
			return
		}
	}
}

func dialWS(t *testing.T, u, key string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(u, "http"), &websocket.DialOptions{HTTPHeader: http.Header{"X-API-Key": {key}}})
	if c != nil {
		t.Cleanup(func() { c.CloseNow() })
	}
	return c, resp, err
}

func TestBrowserStopUnknownNode200(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	for _, path := range []string{"/session/node-z." + hexID + "/browser/", "/session/garbage/browser/?force=true"} {
		code, body := do(t, "DELETE", r.URL+path, nil, clientKey)
		if code != 200 || body != `{"saved_urls":[],"oom_killed":false}`+"\n" {
			t.Fatalf("DELETE %s: got %d %q", path, code, body)
		}
	}
	code, body := do(t, "DELETE", r.URL+"/session/node-a."+hexID+"/browser/", nil, clientKey)
	if code != 200 || !strings.Contains(body, `"path":"/session/node-a.`+hexID+`/browser/"`) {
		t.Fatalf("known node: got %d %s", code, body)
	}
}

func TestCDPUnknownNode4404(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	for _, id := range []string{"node-z." + hexID, "garbage"} {
		u := r.URL + "/session/" + id + "/browser/cdp"
		c, resp, err := dialWS(t, u, clientKey)
		if err != nil {
			t.Fatalf("%s: dial: %v (%+v)", id, err, resp)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err = c.Read(ctx)
		cancel()
		if code := websocket.CloseStatus(err); code != 4404 {
			t.Fatalf("%s: closed with %d (%v), want 4404", id, code, err)
		}
		if code, body := do(t, "GET", u, nil, clientKey); code != 404 || !strings.Contains(body, "Session not found or already closed") {
			t.Fatalf("%s: plain GET got %d %s", id, code, body)
		}
	}
	_, resp, err := dialWS(t, r.URL+"/session/node-z."+hexID+"/browser/cdp", "wrong")
	if err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("wrong key: %+v, %v", resp, err)
	}
}

func TestCDPProxiedWithKeySwap(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	c, resp, err := dialWS(t, r.URL+"/session/node-a."+hexID+"/browser/cdp", clientKey)
	if err != nil {
		t.Fatalf("dial through the router: %v (%+v)", err, resp)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	payload := []byte{0, 1, 2, 0xfe, 0xff}
	if err := c.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	typ, got, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, payload) {
		t.Fatalf("echo through the router: %v %v, %v", typ, got, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, k := range a.keys {
		if k != nodeKey {
			t.Fatalf("node saw key %q", k)
		}
	}
}

func setRouterEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range []string{
		"POC_API_KEY", "POC_API_KEY_FILE", "POC_NODE_API_KEY", "POC_NODE_API_KEY_FILE", "POC_SENTRY_DSN",
		"POC_SENTRY_DSN_FILE", "POC_LOG_LEVEL", "POC_ENVIRONMENT", "POC_SENTRY_TRACES_SAMPLE_RATE",
		"POC_SENTRY_SEND_DEFAULT_PII", "POC_LISTEN", "POC_ROUTER_NODES",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("POC_ROUTER_NODES", "a=http://a:8000")
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func secretFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigKeysFromFiles(t *testing.T) {
	setRouterEnv(t, map[string]string{
		"POC_API_KEY_FILE": secretFile(t, "client\n"), "POC_NODE_API_KEY_FILE": secretFile(t, "node\n"),
	})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientKey != "client" || cfg.NodeKey != "node" {
		t.Fatalf("keys = %q, %q", cfg.ClientKey, cfg.NodeKey)
	}

	setRouterEnv(t, map[string]string{
		"POC_API_KEY": "x", "POC_API_KEY_FILE": secretFile(t, "y"), "POC_NODE_API_KEY": "n",
	})
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "POC_API_KEY_FILE") {
		t.Fatalf("both forms: err = %v", err)
	}
}

func TestLoadConfigSentrySettings(t *testing.T) {
	base := map[string]string{"POC_API_KEY": "c", "POC_NODE_API_KEY": "n"}
	with := func(kv map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}

	setRouterEnv(t, with(nil))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != slog.LevelInfo || cfg.Environment != "production" || cfg.SentryDSN != "" ||
		cfg.SentryTracesSampleRate != 0 || cfg.SentrySendDefaultPII {
		t.Fatalf("defaults: %+v", cfg)
	}

	setRouterEnv(t, with(map[string]string{
		"POC_LOG_LEVEL": "warning", "POC_SENTRY_DSN_FILE": secretFile(t, "https://k@o.example/1\n"),
		"POC_ENVIRONMENT": "local", "POC_SENTRY_TRACES_SAMPLE_RATE": "0.5", "POC_SENTRY_SEND_DEFAULT_PII": "true",
	}))
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != slog.LevelWarn || cfg.SentryDSN != "https://k@o.example/1" || cfg.Environment != "local" ||
		cfg.SentryTracesSampleRate != 0.5 || !cfg.SentrySendDefaultPII {
		t.Fatalf("overrides: %+v", cfg)
	}

	for _, bad := range []map[string]string{
		{"POC_LOG_LEVEL": "loud"}, {"POC_ENVIRONMENT": "staging"}, {"POC_SENTRY_TRACES_SAMPLE_RATE": "2"},
		{"POC_SENTRY_SEND_DEFAULT_PII": "maybe"},
	} {
		setRouterEnv(t, with(bad))
		if _, err := LoadConfig(); err == nil {
			t.Errorf("LoadConfig with %v: want error", bad)
		}
	}
}
