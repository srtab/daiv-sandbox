package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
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
	sessions int
	creates  atomic.Int64
	mu       sync.Mutex
	keys     []string
}

func newFakeNode(t *testing.T, name string, sessions int) *fakeNode {
	t.Helper()
	n := &fakeNode{name: name, sessions: sessions}
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		n.keys = append(n.keys, r.Header.Get("X-API-Key"))
		n.mu.Unlock()
		switch {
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

func (n *fakeNode) seen() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.keys)
}

type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	timers []fakeTimer
	armed  int
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, fakeTimer{at: c.t.Add(d), ch: ch})
	c.armed++
	return ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	pending := c.timers[:0]
	for _, tm := range c.timers {
		if c.t.Before(tm.at) {
			pending = append(pending, tm)
		} else {
			tm.ch <- c.t
		}
	}
	c.timers = pending
}

func (c *fakeClock) armedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armed
}

// waitArmed blocks until n waits have armed a timer, so that many requests are known to be parked.
func (c *fakeClock) waitArmed(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.armedCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d requests parked, want %d", c.armedCount(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

type testRouter struct {
	*httptest.Server
	clock *fakeClock
}

const waitBound = 6 * time.Second

func newBareRouter(t *testing.T) *testRouter {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	cfg := Config{ClientKey: clientKey, NodeKey: nodeKey, AnnounceInterval: 5 * time.Second, ForgetAfter: time.Hour}
	srv := httptest.NewServer(newHandler(cfg, clock))
	t.Cleanup(srv.Close)
	return &testRouter{Server: srv, clock: clock}
}

// newRouter returns a router past its warm-up whose nodes have just announced.
func newRouter(t *testing.T, nodes ...*fakeNode) *testRouter {
	t.Helper()
	r := newBareRouter(t)
	for _, n := range nodes {
		r.announce(t, n)
	}
	r.clock.Advance(16 * time.Second)
	for _, n := range nodes {
		r.announce(t, n)
	}
	return r
}

func (r *testRouter) announce(t *testing.T, n *fakeNode) {
	t.Helper()
	if code, body := r.announceRaw(announcement(n.name, n.URL, n.sessions), nodeKey); code != http.StatusNoContent {
		t.Fatalf("announce %s: got %d %s", n.name, code, body)
	}
}

func (r *testRouter) announceRaw(body, key string) (int, string) {
	req, _ := http.NewRequest("POST", r.URL+"/-/nodes/announce", strings.NewReader(body))
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func announcement(name, u string, sessions int) string {
	return fmt.Sprintf(`{"name":%q,"url":%q,"sessions":%d,"version":"test","draining":false}`, name, u, sessions)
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

func create(t *testing.T, r *testRouter) (int, string) {
	t.Helper()
	return do(t, "POST", r.URL+"/session/", strings.NewReader("{}"), clientKey)
}

type reply struct {
	code int
	body string
}

// start sends a request in the background; recv reads its reply.
func (r *testRouter) start(method, path string) <-chan reply {
	ch := make(chan reply, 1)
	go func() {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("{}")
		}
		req, _ := http.NewRequest(method, r.URL+path, body)
		req.Header.Set("X-API-Key", clientKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- reply{body: err.Error()}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		ch <- reply{resp.StatusCode, string(b)}
	}()
	return ch
}

func recv(t *testing.T, ch <-chan reply) reply {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no reply within 5 s")
		return reply{}
	}
}

// doParked sends a request that waits in the warm-up, then moves the clock to the end of its wait.
func (r *testRouter) doParked(t *testing.T, method, path string) reply {
	t.Helper()
	n := r.clock.armedCount()
	ch := r.start(method, path)
	r.clock.waitArmed(t, n+1)
	r.clock.Advance(waitBound)
	return recv(t, ch)
}

func nodeListing(t *testing.T, r *testRouter) []map[string]any {
	t.Helper()
	code, body := do(t, "GET", r.URL+"/-/nodes/", nil, clientKey)
	if code != 200 {
		t.Fatalf("listing: got %d %s", code, body)
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnnounceAddsLiveNode(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newBareRouter(t)
	r.announce(t, a)
	code, body := create(t, r)
	if code != 200 || !strings.Contains(body, "node-a."+hexID) || a.creates.Load() != 1 {
		t.Fatalf("got %d %s (creates %d)", code, body, a.creates.Load())
	}
}

func TestAnnounceRejects(t *testing.T) {
	r := newBareRouter(t)
	for _, tc := range []struct {
		name, body, key string
		want            int
	}{
		{"missing key", announcement("node-a", "http://a:8000", 0), "", 403},
		{"wrong key", announcement("node-a", "http://a:8000", 0), "wrong", 403},
		{"client key", announcement("node-a", "http://a:8000", 0), clientKey, 403},
		{"dotted name", announcement("a.b", "http://a:8000", 0), nodeKey, 422},
		{"empty name", announcement("", "http://a:8000", 0), nodeKey, 422},
		{"no scheme", announcement("node-a", "node-a:8000", 0), nodeKey, 422},
		{"ftp", announcement("node-a", "ftp://x", 0), nodeKey, 422},
		{"no host", announcement("node-a", "http://", 0), nodeKey, 422},
		{"negative sessions", announcement("node-a", "http://a:8000", -1), nodeKey, 422},
		{"invalid json", "{", nodeKey, 422},
	} {
		if code, body := r.announceRaw(tc.body, tc.key); code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
	if got := nodeListing(t, r); len(got) != 0 {
		t.Fatalf("rejected announcements entered the table: %v", got)
	}
}

func TestAnnounceReplacesURL(t *testing.T) {
	old, moved := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-a", 0)
	r := newRouter(t, old)
	if code, _ := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey); code != 200 {
		t.Fatalf("got %d", code)
	}
	r.announce(t, moved)
	before := old.seen()
	do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey)
	if old.seen() != before || moved.seen() != 1 {
		t.Fatalf("old saw %d (was %d), new saw %d", old.seen(), before, moved.seen())
	}
}

func TestPlacementFewestSessions(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 3), newFakeNode(t, "node-b", 1)
	r := newRouter(t, a, b)
	code, body := create(t, r)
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
	create(t, r)
	if a.creates.Load() != 1 || b.creates.Load() != 0 {
		t.Fatalf("a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
}

func TestPlacementReservesBetweenAnnouncements(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 0)
	r := newRouter(t, a, b)
	create(t, r)
	create(t, r)
	if a.creates.Load() != 1 || b.creates.Load() != 1 {
		t.Fatalf("creates a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
	r.announce(t, a)
	r.announce(t, b)
	create(t, r)
	if a.creates.Load() != 2 {
		t.Fatalf("reservations survived an announcement: a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
}

func TestDockerSessionsGoToANodeWithEngines(t *testing.T) {
	plain, engines := newFakeNode(t, "a", 0), newFakeNode(t, "b", 9)
	r := newRouter(t, plain)
	start := func(body string) (int, string) {
		return do(t, http.MethodPost, r.URL+"/session/", strings.NewReader(body), clientKey)
	}
	r.clock.Advance(time.Hour)
	r.announce(t, plain)
	if code, body := start(`{"base_image":"x","docker":true}`); code != http.StatusBadRequest || !strings.Contains(body, "docker") {
		t.Fatalf("no node runs engines: %d %s", code, body)
	}
	announce := fmt.Sprintf(`{"name":"b","url":%q,"sessions":9,"docker":true}`, engines.URL)
	if code, body := r.announceRaw(announce, nodeKey); code != http.StatusNoContent {
		t.Fatalf("announce: %d %s", code, body)
	}
	if code, body := start(`{"base_image":"x","docker":true}`); code != http.StatusOK || engines.creates.Load() != 1 {
		t.Fatalf("docker session: %d %s", code, body)
	}
	if code, body := start(`{"base_image":"x"}`); code != http.StatusOK || plain.creates.Load() != 1 {
		t.Fatalf("plain session: %d %s", code, body)
	}
	if code, body := start(`not json`); code != http.StatusOK || plain.creates.Load() != 2 {
		t.Fatalf("an invalid body did not reach a node: %d %s", code, body)
	}
	if _, body := do(t, http.MethodGet, r.URL+"/-/capabilities/", nil, ""); !strings.Contains(body, `"node":"b"`) {
		t.Fatalf("capabilities came from %s", body)
	}
}

func TestDockerSessionIsRetriedWhileItsNodeDrains(t *testing.T) {
	plain, engines := newFakeNode(t, "a", 0), newFakeNode(t, "b", 0)
	r := newRouter(t, plain)
	announce := fmt.Sprintf(`{"name":"b","url":%q,"docker":true,"draining":true}`, engines.URL)
	if code, body := r.announceRaw(announce, nodeKey); code != http.StatusNoContent {
		t.Fatalf("announce: %d %s", code, body)
	}
	start := func() int {
		code, _ := do(t, http.MethodPost, r.URL+"/session/", strings.NewReader(`{"base_image":"x","docker":true}`), clientKey)
		return code
	}
	if code := start(); code != http.StatusServiceUnavailable {
		t.Fatalf("draining: %d", code)
	}
	r.clock.Advance(16 * time.Second)
	r.announce(t, plain)
	if code := start(); code != http.StatusServiceUnavailable {
		t.Fatalf("stale: %d", code)
	}
}

func TestStaleNodeGetsNoNewSessions(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 9)
	r := newRouter(t, a, b)
	r.clock.Advance(10 * time.Second)
	r.announce(t, b)
	r.clock.Advance(6 * time.Second)
	create(t, r)
	if a.creates.Load() != 0 || b.creates.Load() != 1 {
		t.Fatalf("creates a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
	code, body := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey)
	if code != 200 || !strings.Contains(body, `"node-a"`) {
		t.Fatalf("stale node's session: got %d %s", code, body)
	}
}

func TestDrainingNodeGetsNoNewSessions(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 9)
	r := newRouter(t, b)
	body := fmt.Sprintf(`{"name":"node-a","url":%q,"sessions":0,"version":"v","draining":true}`, a.URL)
	if code, resp := r.announceRaw(body, nodeKey); code != http.StatusNoContent {
		t.Fatalf("announce: %d %s", code, resp)
	}
	create(t, r)
	if a.creates.Load() != 0 || b.creates.Load() != 1 {
		t.Fatalf("creates a=%d b=%d", a.creates.Load(), b.creates.Load())
	}
	if code, _ := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey); code != 200 {
		t.Fatalf("draining node's session: got %d", code)
	}
	var state string
	for _, n := range nodeListing(t, r) {
		if n["name"] == "node-a" {
			state, _ = n["state"].(string)
		}
	}
	if state != "draining" {
		t.Fatalf("state %q", state)
	}
	r.clock.Advance(16 * time.Second)
	for _, n := range nodeListing(t, r) {
		if n["name"] == "node-a" && n["state"] != "stale" {
			t.Fatalf("draining node that stopped announcing: state %q, want stale", n["state"])
		}
	}
}

func TestNoLiveNodeAnswers503(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	r.clock.Advance(16 * time.Second)
	for _, p := range []string{"/-/version/", "/-/capabilities/"} {
		got := recv(t, r.start("GET", p))
		if got.code != 503 || !strings.Contains(got.body, "No sandbox node is available") {
			t.Fatalf("%s: got %d %s", p, got.code, got.body)
		}
	}
	got := recv(t, r.start("POST", "/session/"))
	if got.code != 503 || !strings.Contains(got.body, "No sandbox node is available") {
		t.Fatalf("create got %d %s", got.code, got.body)
	}
	if n := r.clock.armedCount(); n != 0 {
		t.Fatalf("%d requests waited after the warm-up", n)
	}
}

func TestVersionGoesToALiveNode(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	code, body := do(t, "GET", r.URL+"/-/version/", nil, "")
	if code != 200 || !strings.Contains(body, `"/-/version/"`) {
		t.Fatalf("got %d %s", code, body)
	}
}

func TestWarmupAnswers503ForUnknownNode(t *testing.T) {
	r := newBareRouter(t)
	r.clock.Advance(10 * time.Second)
	id := "node-z." + hexID
	got := r.doParked(t, "GET", "/session/"+id+"/")
	if got.code != 503 || !strings.Contains(got.body, "Session '"+id+"' could not be reached") {
		t.Fatalf("got %d %s", got.code, got.body)
	}
}

func TestWarmupAnswers503ForUnknownNodeTeardown(t *testing.T) {
	r := newBareRouter(t)
	r.clock.Advance(10 * time.Second)
	id := "node-z." + hexID
	for _, path := range []string{"/session/" + id + "/browser/", "/session/" + id + "/"} {
		if got := r.doParked(t, "DELETE", path); got.code != 503 || !strings.Contains(got.body, "could not be reached") {
			t.Fatalf("DELETE %s: got %d %s", path, got.code, got.body)
		}
	}
}

func TestWarmupStartsAtTheFirstAnnouncement(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newBareRouter(t)
	r.clock.Advance(12 * time.Second)
	r.announce(t, a)
	r.clock.Advance(4 * time.Second)
	n := r.clock.armedCount()
	ch := r.start("GET", "/session/node-z."+hexID+"/")
	r.clock.waitArmed(t, n+1)
	r.announce(t, a)
	r.clock.Advance(waitBound)
	if got := recv(t, ch); got.code != 503 || !strings.Contains(got.body, "could not be reached") {
		t.Fatalf("unknown node 4 s after the first announcement: got %d %s, want 503", got.code, got.body)
	}
}

func TestWarmupWaitIsServedOnceANodeAnnounces(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newBareRouter(t)
	n := r.clock.armedCount()
	create := r.start("POST", "/session/")
	version := r.start("GET", "/-/version/")
	session := r.start("GET", "/session/node-a."+hexID+"/")
	r.clock.waitArmed(t, n+3)
	r.announce(t, a)
	if got := recv(t, create); got.code != 200 || !strings.Contains(got.body, "node-a."+hexID) {
		t.Fatalf("create: got %d %s", got.code, got.body)
	}
	if got := recv(t, version); got.code != 200 || !strings.Contains(got.body, `"/-/version/"`) {
		t.Fatalf("version: got %d %s", got.code, got.body)
	}
	if got := recv(t, session); got.code != 200 || !strings.Contains(got.body, `"node-a"`) {
		t.Fatalf("session: got %d %s", got.code, got.body)
	}
}

func TestWarmupCreateAnswers503AtTheBound(t *testing.T) {
	r := newBareRouter(t)
	n := r.clock.armedCount()
	ch := r.start("POST", "/session/")
	r.clock.waitArmed(t, n+1)
	r.clock.Advance(waitBound - time.Nanosecond)
	select {
	case got := <-ch:
		t.Fatalf("answered before the bound: %d %s", got.code, got.body)
	case <-time.After(50 * time.Millisecond):
	}
	r.clock.Advance(time.Nanosecond)
	if got := recv(t, ch); got.code != 503 || !strings.Contains(got.body, "No sandbox node is available") {
		t.Fatalf("got %d %s", got.code, got.body)
	}
}

// Nodes keep announcing while routers restart, each at its own moment: no request to a live node may fail for it.
func TestRestartedRouterLosesNoRequest(t *testing.T) {
	const interval = 500 * time.Millisecond
	nodes := []*fakeNode{newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 0), newFakeNode(t, "node-c", 0)}
	for seed := range uint64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 0))
			cfg := Config{ClientKey: clientKey, NodeKey: nodeKey, AnnounceInterval: interval, ForgetAfter: time.Hour}
			r := &testRouter{Server: httptest.NewServer(NewHandler(cfg))}
			t.Cleanup(r.Close)
			var wg sync.WaitGroup
			for _, n := range nodes {
				phase := time.Duration(rng.Int64N(int64(interval)))
				wg.Go(func() {
					time.Sleep(phase)
					for range 3 {
						if code, body := r.announceRaw(announcement(n.name, n.URL, 0), nodeKey); code != http.StatusNoContent {
							t.Errorf("announce %s = %d %s", n.name, code, body)
						}
						time.Sleep(interval)
					}
				})
			}
			for range 12 {
				at := time.Duration(rng.Int64N(int64(2 * interval)))
				method, path := "POST", "/session/"
				if n := rng.IntN(len(nodes) + 1); n < len(nodes) {
					method, path = "GET", "/session/"+nodes[n].name+"."+hexID+"/"
				}
				wg.Go(func() {
					time.Sleep(at)
					if got := <-r.start(method, path); got.code != http.StatusOK {
						t.Errorf("%s %s %v after the restart = %d %s", method, path, at, got.code, got.body)
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestWarmupWaitEndsWithTheRequestContext(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	rt := newHandler(Config{ClientKey: clientKey, NodeKey: nodeKey}, clock)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if p := rt.await(ctx, func() *httputil.ReverseProxy { return nil }); p != nil || clock.armedCount() != 1 {
		t.Fatalf("await = %v after %d waits, want nil after 1", p, clock.armedCount())
	}
}

func TestWarmupWaitEndsWhenTheClientGoesAway(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	rt := newHandler(Config{ClientKey: clientKey, NodeKey: nodeKey}, clock)
	returned := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		rt.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/session/node-z."+hexID+"/", nil)
	req.Header.Set("X-API-Key", clientKey)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	clock.waitArmed(t, 1)
	cancel()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("the parked request outlived its client")
	}
	if n := clock.armedCount(); n != 1 {
		t.Fatalf("%d waits armed, want 1", n)
	}
}

func TestLoadConfigForgetMustExceedLiveWindow(t *testing.T) {
	for _, forget := range []string{"15", "14", "1"} {
		setRouterEnv(t, map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n", "DAIV_SANDBOX_NODE_FORGET_SECONDS": forget})
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_NODE_FORGET_SECONDS") {
			t.Errorf("forget %s with interval 5: err = %v", forget, err)
		}
	}
	setRouterEnv(t, map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n", "DAIV_SANDBOX_NODE_FORGET_SECONDS": "16"})
	if _, err := LoadConfig(); err != nil {
		t.Errorf("forget 16: %v", err)
	}
}

func TestNodesListingCarriesClockWarning(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	if got := nodeListing(t, r); got[0]["clock_warning"] != nil {
		t.Fatalf("no warning expected: %v", got)
	}
	body := fmt.Sprintf(`{"name":"node-a","url":%q,"sessions":0,"version":"v","draining":false,"clock_warning":"slow clock"}`, a.URL)
	if code, resp := r.announceRaw(body, nodeKey); code != http.StatusNoContent {
		t.Fatalf("announce: %d %s", code, resp)
	}
	if got := nodeListing(t, r); got[0]["clock_warning"] != "slow clock" {
		t.Fatalf("got %v", got)
	}
}

func TestUnknownNodeAfterWarmupAnswersAsToday(t *testing.T) {
	r := newRouter(t, newFakeNode(t, "node-a", 0))
	id := "node-z." + hexID
	if got := recv(t, r.start("GET", "/session/"+id+"/")); got.code != 404 || !strings.Contains(got.body, "Session not found or already closed") {
		t.Fatalf("GET got %d %s", got.code, got.body)
	}
	if got := recv(t, r.start("DELETE", "/session/"+id+"/browser/")); got.code != 200 || got.body != `{"saved_urls":[],"oom_killed":false}`+"\n" {
		t.Fatalf("DELETE browser got %d %q", got.code, got.body)
	}
	if got := recv(t, r.start("DELETE", "/session/"+id+"/")); got.code != 204 {
		t.Fatalf("DELETE got %d", got.code)
	}
	if n := r.clock.armedCount(); n != 0 {
		t.Fatalf("%d requests waited after the warm-up", n)
	}
}

func TestForgottenNodeBecomesUnknown(t *testing.T) {
	a := newFakeNode(t, "node-a", 0)
	r := newRouter(t, a)
	r.clock.Advance(30 * time.Minute)
	if code, _ := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey); code != 200 {
		t.Fatalf("remembered node: got %d", code)
	}
	r.clock.Advance(2 * time.Hour)
	if code, _ := do(t, "GET", r.URL+"/session/node-a."+hexID+"/", nil, clientKey); code != 404 {
		t.Fatalf("forgotten node: got %d", code)
	}
	if got := nodeListing(t, r); len(got) != 0 {
		t.Fatalf("forgotten node still listed: %v", got)
	}
}

func TestRouterHealthIndependentOfNodes(t *testing.T) {
	r := newBareRouter(t)
	if code, body := do(t, "GET", r.URL+"/-/health/", nil, ""); code != 200 || !strings.Contains(body, `"ok"`) {
		t.Fatalf("got %d %s", code, body)
	}
}

func TestNodesListing(t *testing.T) {
	a := newFakeNode(t, "node-a", 2)
	r := newRouter(t, a)
	got := nodeListing(t, r)
	if len(got) != 1 || got[0]["name"] != "node-a" || got[0]["state"] != "live" || got[0]["url"] != a.URL ||
		got[0]["sessions"] != float64(2) || got[0]["version"] != "test" || got[0]["draining"] != false ||
		got[0]["last_seen"] == nil {
		t.Fatalf("got %v", got)
	}
	r.clock.Advance(16 * time.Second)
	if got := nodeListing(t, r); got[0]["state"] != "stale" {
		t.Fatalf("got %v", got)
	}
	for _, key := range []string{"", "wrong", nodeKey} {
		if code, _ := do(t, "GET", r.URL+"/-/nodes/", nil, key); code != 403 {
			t.Fatalf("key %q: got %d", key, code)
		}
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

func TestConcurrentCreatesSpread(t *testing.T) {
	a, b := newFakeNode(t, "node-a", 0), newFakeNode(t, "node-b", 0)
	r := newRouter(t, a, b)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			create(t, r)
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
		"DAIV_SANDBOX_API_KEY", "DAIV_SANDBOX_API_KEY_FILE", "DAIV_SANDBOX_NODE_API_KEY", "DAIV_SANDBOX_NODE_API_KEY_FILE", "DAIV_SANDBOX_SENTRY_DSN",
		"DAIV_SANDBOX_SENTRY_DSN_FILE", "DAIV_SANDBOX_LOG_LEVEL", "DAIV_SANDBOX_ENVIRONMENT", "DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE",
		"DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII", "DAIV_SANDBOX_HOST", "DAIV_SANDBOX_PORT", "DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS",
		"DAIV_SANDBOX_NODE_FORGET_SECONDS",
	} {
		t.Setenv(k, "")
	}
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
		"DAIV_SANDBOX_API_KEY_FILE": secretFile(t, "client\n"), "DAIV_SANDBOX_NODE_API_KEY_FILE": secretFile(t, "node\n"),
	})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientKey != "client" || cfg.NodeKey != "node" {
		t.Fatalf("keys = %q, %q", cfg.ClientKey, cfg.NodeKey)
	}

	setRouterEnv(t, map[string]string{
		"DAIV_SANDBOX_API_KEY": "x", "DAIV_SANDBOX_API_KEY_FILE": secretFile(t, "y"), "DAIV_SANDBOX_NODE_API_KEY": "n",
	})
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAIV_SANDBOX_API_KEY_FILE") {
		t.Fatalf("both forms: err = %v", err)
	}
}

func TestLoadConfigSentrySettings(t *testing.T) {
	base := map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n"}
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
		"DAIV_SANDBOX_LOG_LEVEL": "warning", "DAIV_SANDBOX_SENTRY_DSN_FILE": secretFile(t, "https://k@o.example/1\n"),
		"DAIV_SANDBOX_ENVIRONMENT": "local", "DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE": "0.5", "DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII": "true",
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
		{"DAIV_SANDBOX_LOG_LEVEL": "loud"}, {"DAIV_SANDBOX_ENVIRONMENT": "staging"}, {"DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE": "2"},
		{"DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII": "maybe"},
	} {
		setRouterEnv(t, with(bad))
		if _, err := LoadConfig(); err == nil {
			t.Errorf("LoadConfig with %v: want error", bad)
		}
	}
}

func TestLoadConfigDropsRouterNodes(t *testing.T) {
	setRouterEnv(t, map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n"})
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("DAIV_SANDBOX_ROUTER_NODES must not be required: %v", err)
	}
	if cfg.AnnounceInterval != 5*time.Second || cfg.ForgetAfter != 86400*time.Second {
		t.Fatalf("defaults: %v, %v", cfg.AnnounceInterval, cfg.ForgetAfter)
	}

	setRouterEnv(t, map[string]string{
		"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n", "DAIV_SANDBOX_ROUTER_NODES": "garbage",
		"DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS": "2", "DAIV_SANDBOX_NODE_FORGET_SECONDS": "60",
	})
	cfg, err = LoadConfig()
	if err != nil || cfg.AnnounceInterval != 2*time.Second || cfg.ForgetAfter != time.Minute {
		t.Fatalf("overrides: %+v, %v", cfg, err)
	}
	for _, bad := range []map[string]string{
		{"DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS": "0"}, {"DAIV_SANDBOX_NODE_FORGET_SECONDS": "-1"}, {"DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS": "x"},
	} {
		bad["DAIV_SANDBOX_API_KEY"], bad["DAIV_SANDBOX_NODE_API_KEY"] = "c", "n"
		setRouterEnv(t, bad)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("LoadConfig with %v: want error", bad)
		}
	}
}

func TestLoadConfigListen(t *testing.T) {
	keys := map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n"}
	setRouterEnv(t, keys)
	cfg, err := LoadConfig()
	if err != nil || cfg.Listen != "0.0.0.0:8000" {
		t.Fatalf("default Listen = %q, %v", cfg.Listen, err)
	}
	setRouterEnv(t, map[string]string{
		"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n", "DAIV_SANDBOX_HOST": "127.0.0.1", "DAIV_SANDBOX_PORT": "9100",
	})
	if cfg, err = LoadConfig(); err != nil || cfg.Listen != "127.0.0.1:9100" {
		t.Fatalf("Listen = %q, %v", cfg.Listen, err)
	}
}

func TestStartWarnsAboutUnusedSettings(t *testing.T) {
	setRouterEnv(t, map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n"})
	t.Setenv("DAIV_SANDBOX_REDIS_URL", "x")
	t.Setenv("DAIV_SANDBOX_TYPO", "y")
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, used, err := LoadConfigUsed()
	if err != nil {
		t.Fatal(err)
	}
	WarnUnused(used)

	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "level=WARN") || !strings.Contains(out, `msg="settings ignored"`) ||
		!strings.Contains(out, "retired=[DAIV_SANDBOX_REDIS_URL]") || !strings.Contains(out, "unknown=[DAIV_SANDBOX_TYPO]") {
		t.Fatalf("log output:\n%s", out)
	}
}

func TestNodeOnlySettingIsUnknownToTheRouter(t *testing.T) {
	setRouterEnv(t, map[string]string{"DAIV_SANDBOX_API_KEY": "c", "DAIV_SANDBOX_NODE_API_KEY": "n"})
	t.Setenv("DAIV_SANDBOX_RUNTIME", "runsc")
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	_, used, _ := LoadConfigUsed()
	WarnUnused(used)
	if !strings.Contains(buf.String(), "unknown=[DAIV_SANDBOX_RUNTIME]") {
		t.Fatalf("log output: %s", buf.String())
	}
}

func TestRouterServesDocsItself(t *testing.T) {
	r := newBareRouter(t)
	for path, ctype := range map[string]string{
		"/openapi.json": "application/json",
		"/docs":         "text/html; charset=utf-8",
		"/redoc":        "text/html; charset=utf-8",
	} {
		resp, err := http.Get(r.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != ctype {
			t.Errorf("%s: %d %q", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
}

func TestRouterSlashRedirects(t *testing.T) {
	r := newBareRouter(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tc := range []struct{ method, path, location, resolved string }{
		{"POST", "/session?a=1", "session/?a=1", "/session/?a=1"},
		{"GET", "/-/health", "health/", "/-/health/"},
		{"GET", "/-/version", "version/", "/-/version/"},
		{"GET", "/-/capabilities", "capabilities/", "/-/capabilities/"},
		{"GET", "/-/nodes", "nodes/", "/-/nodes/"},
		{"GET", "/docs/?b=2", "../docs?b=2", "/docs?b=2"},
	} {
		req, _ := http.NewRequest(tc.method, r.URL+tc.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 307 || resp.Header.Get("Location") != tc.location {
			t.Errorf("%s %s: %d %q, want 307 %q", tc.method, tc.path, resp.StatusCode, resp.Header.Get("Location"), tc.location)
		}
		base, _ := url.Parse("http://router.example/prefix" + tc.path)
		ref, err := url.Parse(resp.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := base.ResolveReference(ref).String(), "http://router.example/prefix"+tc.resolved; got != want {
			t.Errorf("%s %s: Location resolves to %q, want %q", tc.method, tc.path, got, want)
		}
	}
}

// A secret pasted into any setting, or into its _FILE, must not reach the error, which goes to logs and Sentry.
func TestConfigErrorsNeverShowAPastedSecret(t *testing.T) {
	const secret = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIHNlY3JldA\n-----END PRIVATE KEY-----"
	_, used, _ := LoadConfigUsed()
	if len(used) < 8 {
		t.Fatalf("only %d settings read: %v", len(used), used)
	}
	for _, name := range used {
		for _, name := range []string{name, name + "_FILE"} {
			t.Run(name, func(t *testing.T) {
				t.Setenv(name, secret)
				if _, _, err := LoadConfigUsed(); err != nil && strings.Contains(err.Error(), "BEGIN PRIVATE") {
					t.Errorf("the error shows the value: %.200v", err)
				}
			})
		}
	}
}
