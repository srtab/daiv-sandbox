package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

type routerStub struct {
	mu     sync.Mutex
	posts  []api.NodeAnnouncement
	keys   []string
	status int
}

func (s *routerStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var a api.NodeAnnouncement
	_ = json.NewDecoder(r.Body).Decode(&a)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posts = append(s.posts, a)
	s.keys = append(s.keys, r.Header.Get("X-API-Key"))
	if r.URL.Path != api.AnnouncePath || r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *routerStub) got() []api.NodeAnnouncement {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]api.NodeAnnouncement(nil), s.posts...)
}

func (s *routerStub) setStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = code
}

func serveStub(t *testing.T, l net.Listener) (*routerStub, string) {
	t.Helper()
	s := &routerStub{}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: s}}
	srv.Start()
	t.Cleanup(srv.Close)
	return s, l.Addr().String()
}

func stubOn(t *testing.T) (*routerStub, string, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s, addr := serveStub(t, l)
	host, port, _ := net.SplitHostPort(addr)
	return s, host, port
}

func staticLookup(m map[string][]string) func(context.Context, string) ([]string, error) {
	return func(_ context.Context, host string) ([]string, error) { return m[host], nil }
}

func announceCfg(t *testing.T, routers ...string) Config {
	cfg := testConfig()
	cfg.APIKey = "node-secret"
	cfg.Routers = routers
	cfg.AdvertiseURL = "http://10.0.0.5:8000"
	cfg.AnnounceInterval = time.Hour
	cfg.StateDir = t.TempDir()
	return cfg
}

func TestAnnounceReachesEveryResolvedAddress(t *testing.T) {
	l1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s1, addr1 := serveStub(t, l1)
	_, port, _ := net.SplitHostPort(addr1)
	l2, err := net.Listen("tcp", "127.0.0.2:"+port)
	if err != nil {
		t.Skipf("cannot bind 127.0.0.2: %v", err)
	}
	s2, _ := serveStub(t, l2)

	cfg := announceCfg(t, "routers:"+port)
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"routers": {"127.0.0.1", "127.0.0.2"}}), http.DefaultClient)
	a.AnnounceOnce(testCtx(t))

	for i, s := range []*routerStub{s1, s2} {
		posts := s.got()
		if len(posts) != 1 {
			t.Fatalf("router %d got %d announcements, want 1", i+1, len(posts))
		}
		if posts[0].Name != "node-a" || posts[0].URL != "http://10.0.0.5:8000" {
			t.Fatalf("router %d body %+v", i+1, posts[0])
		}
		if s.keys[0] != "node-secret" {
			t.Fatalf("router %d key %q", i+1, s.keys[0])
		}
	}
}

func TestAnnounceBodyReportsState(t *testing.T) {
	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	cfg.ClockWarning = "tsc is slow"
	m, _ := newTestManager(t, cfg)
	create(t, m, api.StartSessionRequest{})
	want, err := m.Count(testCtx(t))
	if err != nil || want == 0 {
		t.Fatalf("Count = %d, %v", want, err)
	}
	NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient).AnnounceOnce(testCtx(t))

	posts := s.got()
	if len(posts) != 1 {
		t.Fatalf("posts = %d", len(posts))
	}
	got := posts[0]
	if got.Sessions != want || got.Version != obs.Version || got.Draining || got.ClockWarning != "tsc is slow" {
		t.Fatalf("body %+v, want sessions %d version %q", got, want, obs.Version)
	}
}

func TestAnnounceFailureLoggedOncePerAddress(t *testing.T) {
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	portStr := strconv.Itoa(port)

	cfg := announceCfg(t, "r:"+portStr)
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {"127.0.0.1"}}), http.DefaultClient)
	for range 3 {
		a.AnnounceOnce(testCtx(t))
	}
	if n := logs.count(slog.LevelWarn); n != 1 {
		t.Fatalf("warns = %d, want 1", n)
	}

	l2, err := net.Listen("tcp", "127.0.0.1:"+portStr)
	if err != nil {
		t.Skipf("port taken: %v", err)
	}
	serveStub(t, l2)
	a.AnnounceOnce(testCtx(t))
	a.AnnounceOnce(testCtx(t))
	if n := logs.count(slog.LevelInfo); n != 1 {
		t.Fatalf("infos = %d, want 1", n)
	}
	if !logs.has("router reachable again") {
		t.Fatal("missing 'router reachable again'")
	}
	for _, line := range logs.lines() {
		if strings.Contains(line, "node-secret") {
			t.Fatalf("key leaked in log: %s", line)
		}
	}
}

func TestAnnounceRunsEveryInterval(t *testing.T) {
	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	cfg.AnnounceInterval = 20 * time.Millisecond
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	time.Sleep(70 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
	n := len(s.got())
	if n < 2 || n > 5 {
		t.Fatalf("announcements = %d, want 2-5", n)
	}
	time.Sleep(50 * time.Millisecond)
	if len(s.got()) != n {
		t.Fatal("announcing continued after cancel")
	}
}

func TestDrainTriggersImmediateAnnounce(t *testing.T) {
	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	waitFor(t, time.Second, func() bool { return len(s.got()) == 1 })

	if err := m.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, func() bool {
		p := s.got()
		return len(p) >= 2 && p[len(p)-1].Draining
	})
}

func TestFinalDrainAnnouncesDraining(t *testing.T) {
	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)
	a.FinalDrain(testCtx(t))

	posts := s.got()
	if len(posts) != 1 || !posts[0].Draining {
		t.Fatalf("posts = %+v", posts)
	}
	if m.Draining() {
		t.Fatal("FinalDrain must not persist the drain flag")
	}
}

func TestDrainEndpoints(t *testing.T) {
	cfg := testConfig()
	cfg.StateDir = t.TempDir()
	a := newAPI(t, cfg)

	status := func() api.NodeStatus {
		return decode[api.NodeStatus](t, a.expect(http.StatusOK, "GET", "/-/node/", nil))
	}
	if status().Draining {
		t.Fatal("draining at start")
	}
	a.expect(http.StatusNoContent, "POST", "/-/node/drain", nil)
	if !a.m.Draining() || !status().Draining {
		t.Fatal("not draining after POST")
	}
	a.expect(http.StatusNoContent, "DELETE", "/-/node/drain", nil)
	if a.m.Draining() || status().Draining {
		t.Fatal("still draining after DELETE")
	}
	for _, method := range []string{"POST", "DELETE"} {
		a.expect(http.StatusForbidden, method, "/-/node/drain", nil, withKey(""))
		a.expect(http.StatusForbidden, method, "/-/node/drain", nil, withKey("nope"))
	}
}

func TestDrainSurvivesRestart(t *testing.T) {
	cfg := testConfig()
	cfg.StateDir = filepath.Join(t.TempDir(), "not", "yet")
	m, f := newTestManager(t, cfg)
	if err := m.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	if !NewManager(cfg, f, openStore(t), nil).Draining() {
		t.Fatal("drain lost across restart")
	}
	if err := m.SetDraining(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "draining")); !os.IsNotExist(err) {
		t.Fatalf("flag file remains: %v", err)
	}
	if NewManager(cfg, f, openStore(t), nil).Draining() {
		t.Fatal("cleared drain came back")
	}
}

func TestDrainingNodeServesExistingSessions(t *testing.T) {
	cfg := testConfig()
	cfg.StateDir = t.TempDir()
	a := newAPI(t, cfg)
	id := a.createSession(api.StartSessionRequest{})
	a.expect(http.StatusNoContent, "DELETE", "/session/"+id+"/", nil)
	if err := a.m.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	a.expect(http.StatusNoContent, "GET", "/session/"+id+"/", nil)
	if n, _ := a.m.Count(testCtx(t)); n != 1 {
		t.Fatalf("running sessions = %d, want 1 (warmed)", n)
	}
}

func TestAnnounceURLIsParsable(t *testing.T) {
	if _, err := url.Parse(announceURL("10.0.0.1:8000")); err != nil {
		t.Fatal(err)
	}
	if got := announceURL(net.JoinHostPort("::1", "8000")); got != "http://[::1]:8000"+api.AnnouncePath {
		t.Fatalf("ipv6 url %q", got)
	}
}

type request struct{ dialed, host, path string }

func TestAnnounceHostPortEntryForms(t *testing.T) {
	for _, tc := range []struct {
		entry string
		want  request
	}{
		{"r:8000", request{"127.0.0.1:8000", "127.0.0.1:8000", api.AnnouncePath}},
		{"r:8000/prefix", request{"127.0.0.1:8000", "127.0.0.1:8000", "/prefix" + api.AnnouncePath}},
		{"r:", request{"127.0.0.1:80", "127.0.0.1", api.AnnouncePath}},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			var mu sync.Mutex
			var got request
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				got.host, got.path = r.Host, r.URL.Path
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(srv.Close)
			dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
				mu.Lock()
				got.dialed = addr
				mu.Unlock()
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}
			tr := &http.Transport{DialContext: dial}
			t.Cleanup(tr.CloseIdleConnections)

			cfg := announceCfg(t, tc.entry)
			m, _ := newTestManager(t, cfg)
			lookup := staticLookup(map[string][]string{"r": {"127.0.0.1"}})
			NewAnnouncer(m, cfg, lookup, &http.Client{Transport: tr}).AnnounceOnce(testCtx(t))

			mu.Lock()
			defer mu.Unlock()
			if got != tc.want {
				t.Fatalf("announced %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestAnnouncerIgnoresProxySettings(t *testing.T) {
	cfg := announceCfg(t, "r:8000")
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(nil), nil)
	for name, c := range map[string]*http.Client{"host:port": a.client, "URL": a.clientTo("127.0.0.1:443")} {
		if tr, ok := c.Transport.(*http.Transport); !ok || tr.Proxy != nil {
			t.Errorf("%s entries: transport %+v, want one without a proxy", name, c.Transport)
		}
	}
}

func serveTLSStub(t *testing.T, addr string, h http.Handler) *httptest.Server {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot bind %s: %v", addr, err)
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: h, ErrorLog: log.New(io.Discard, "", 0)}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func tlsAnnouncer(t *testing.T, ca *httptest.Server, routers string, lookup map[string][]string) *Announcer {
	t.Helper()
	prev := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no DNS in tests")
	}}
	t.Cleanup(func() { net.DefaultResolver = prev })

	cfg := announceCfg(t, routers)
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(lookup), nil)
	a.clientTo = func(target string) *http.Client {
		c := clientTo(target)
		c.Transport.(*http.Transport).TLSClientConfig = ca.Client().Transport.(*http.Transport).TLSClientConfig
		return c
	}
	return a
}

// example.com is the name in httptest's certificate.
func TestAnnounceOverTLSReachesEveryResolvedAddress(t *testing.T) {
	s1, s2 := &routerStub{}, &routerStub{}
	srv := serveTLSStub(t, "127.0.0.1:0", s1)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	serveTLSStub(t, "127.0.0.2:"+port, s2)

	a := tlsAnnouncer(t, srv, "https://example.com:"+port, map[string][]string{"example.com": {"127.0.0.1", "127.0.0.2"}})
	const rounds = 3
	for range rounds {
		a.AnnounceOnce(testCtx(t))
	}
	for i, s := range []*routerStub{s1, s2} {
		if n := len(s.got()); n != rounds || s.keys[0] != "node-secret" {
			t.Fatalf("router %d got %d announcements with keys %q, want %d", i+1, n, s.keys, rounds)
		}
	}
}

func TestAnnounceOverTLSChecksTheRouterName(t *testing.T) {
	s := &routerStub{}
	srv := serveTLSStub(t, "127.0.0.1:0", s)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	a := tlsAnnouncer(t, srv, "https://router.test:"+port, map[string][]string{"router.test": {"127.0.0.1"}})
	a.AnnounceOnce(testCtx(t))
	if n := len(s.got()); n != 0 {
		t.Fatalf("announced %d times to a router whose certificate names another host", n)
	}
	if !a.failing["127.0.0.1:"+port] {
		t.Fatal("the refused certificate was not recorded as a failure")
	}
}

func TestAnnounceOverTLSFollowsNoRedirect(t *testing.T) {
	plain, host, plainPort := stubOn(t)
	target := "http://" + net.JoinHostPort(host, plainPort) + api.AnnouncePath
	srv := serveTLSStub(t, "127.0.0.1:0", http.RedirectHandler(target, http.StatusTemporaryRedirect))
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	a := tlsAnnouncer(t, srv, "https://example.com:"+port, map[string][]string{"example.com": {"127.0.0.1"}})
	a.AnnounceOnce(testCtx(t))
	if n := len(plain.got()); n != 0 {
		t.Fatalf("the key followed a redirect to plain http %d times", n)
	}
	if !a.failing["127.0.0.1:"+port] {
		t.Fatal("the redirect was not recorded as a failure")
	}
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (l *logRecorder) has(msg string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.records {
		if r.msg == msg {
			return true
		}
	}
	return false
}

func (l *logRecorder) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		out = append(out, r.line)
	}
	return out
}

func TestDefaultAdvertiseURL(t *testing.T) {
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	cfg.AdvertiseURL, cfg.Listen = "", ":8000"
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)
	a.localAddr = func(router string) (string, error) { return "10.1.2.3", nil }
	a.AnnounceOnce(testCtx(t))
	a.AnnounceOnce(testCtx(t))
	if p := s.got(); len(p) != 2 || p[0].URL != "http://10.1.2.3:8000" {
		t.Fatalf("posts %+v", p)
	}
	if lines := logs.lines(); logs.count(slog.LevelInfo) != 1 || lines[0] != "advertise URL derived url=http://10.1.2.3:8000" {
		t.Fatalf("want the derived URL logged once at Info: %q", lines)
	}

	cfg.Routers = []string{"127.0.0.1:9000"}
	got, err := NewAnnouncer(m, cfg, staticLookup(nil), http.DefaultClient).advertiseURL()
	if err != nil || got != "http://127.0.0.1:8000" {
		t.Fatalf("real derivation = %q, %v", got, err)
	}
}

func TestAnnounceStartsOnceRouterNameResolves(t *testing.T) {
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s, host, port := stubOn(t)
	cfg := announceCfg(t, "tasks.sandbox:"+port)
	cfg.AdvertiseURL, cfg.Listen = "", ":8000"
	m, _ := newTestManager(t, cfg)
	var mu sync.Mutex
	resolves := false
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"tasks.sandbox": {host}}), http.DefaultClient)
	a.localAddr = func(string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if !resolves {
			return "", errors.New("no such host")
		}
		return "10.1.2.3", nil
	}
	for range 3 {
		a.AnnounceOnce(testCtx(t))
	}
	if len(s.got()) != 0 || logs.count(slog.LevelWarn) != 1 {
		t.Fatalf("posts %d warns %d, want 0 and 1", len(s.got()), logs.count(slog.LevelWarn))
	}
	mu.Lock()
	resolves = true
	mu.Unlock()
	a.AnnounceOnce(testCtx(t))
	a.AnnounceOnce(testCtx(t))
	posts := s.got()
	if len(posts) != 2 || posts[0].URL != "http://10.1.2.3:8000" {
		t.Fatalf("posts %+v", posts)
	}
	if logs.count(slog.LevelInfo) != 1 {
		t.Fatalf("infos = %d, want 1", logs.count(slog.LevelInfo))
	}
}

func TestAdvertiseWarningForUnresolvedRouterName(t *testing.T) {
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cfg := announceCfg(t, "tasks.router:8000")
	cfg.AdvertiseURL, cfg.Listen = "", ":8000"
	m, _ := newTestManager(t, cfg)
	a := NewAnnouncer(m, cfg, staticLookup(nil), http.DefaultClient)
	a.localAddr = func(string) (string, error) {
		return "", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "tasks.router", IsNotFound: true}}
	}
	a.AnnounceOnce(testCtx(t))
	lines := logs.lines()
	if len(lines) != 1 || !strings.Contains(lines[0], "does not resolve yet") || !strings.Contains(lines[0], "retry") ||
		strings.Contains(lines[0], "DAIV_SANDBOX_ADVERTISE_URL") {
		t.Fatalf("want a retry notice without the setting advice: %q", lines)
	}
}

type announced struct {
	sessions int
	draining bool
}

func countRig(t *testing.T) (*logRecorder, *Manager, func(fail bool), func() []announced) {
	t.Helper()
	logs := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	m, f := newTestManager(t, cfg)
	create(t, m, api.StartSessionRequest{})
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)
	round := func(fail bool) {
		f.set(func(f *fakeDriver) {
			f.listErr = nil
			if fail {
				f.listErr = map[string]error{"List": errors.New("docker down")}
			}
		})
		a.AnnounceOnce(testCtx(t))
	}
	posts := func() []announced {
		var out []announced
		for _, p := range s.got() {
			out = append(out, announced{p.Sessions, p.Draining})
		}
		return out
	}
	return logs, m, round, posts
}

const (
	failedOnce  = "counting sessions failed; announcing the last count"
	failedTwice = "counting sessions failed again; announcing draining until it works again"
	worksAgain  = "counting sessions works again"
)

func countingLines(l *logRecorder) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		if strings.HasPrefix(r.msg, "counting sessions") {
			out = append(out, r.msg)
		}
	}
	return out
}

func TestAnnounceOneFailedCountKeepsTheLastCount(t *testing.T) {
	logs, m, round, posts := countRig(t)
	for _, fail := range []bool{false, true, false} {
		round(fail)
	}

	if got, want := posts(), []announced{{1, false}, {1, false}, {1, false}}; !slices.Equal(got, want) {
		t.Fatalf("announced %v, want %v", got, want)
	}
	if m.Draining() {
		t.Fatal("a failing count must not persist the drain flag")
	}
	if got, want := countingLines(logs), []string{failedOnce, worksAgain}; !slices.Equal(got, want) {
		t.Fatalf("logged %q, want %q", got, want)
	}
}

func TestAnnounceDrainingFromTheSecondFailedCount(t *testing.T) {
	logs, m, round, posts := countRig(t)
	for _, fail := range []bool{false, true, true, true, false, true, false} {
		round(fail)
	}

	want := []announced{{1, false}, {1, false}, {1, true}, {1, true}, {1, false}, {1, false}, {1, false}}
	if got := posts(); !slices.Equal(got, want) {
		t.Fatalf("announced %v, want %v", got, want)
	}
	if m.Draining() {
		t.Fatal("a failing count must not persist the drain flag")
	}
	want2 := []string{failedOnce, failedTwice, worksAgain, failedOnce, worksAgain}
	if got := countingLines(logs); !slices.Equal(got, want2) {
		t.Fatalf("logged %q, want %q", got, want2)
	}
}

func TestAnnounceCountRecoveryKeepsThePersistedDrain(t *testing.T) {
	_, m, round, posts := countRig(t)
	if err := m.SetDraining(true); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{true, true, false} {
		round(fail)
	}

	if got, want := posts(), []announced{{0, true}, {0, true}, {1, true}}; !slices.Equal(got, want) {
		t.Fatalf("announced %v, want %v", got, want)
	}
	if !m.Draining() {
		t.Fatal("the persisted drain flag was cleared")
	}
}

func TestAnnounceCountHangDoesNotHoldUpTheRound(t *testing.T) {
	s, host, port := stubOn(t)
	cfg := announceCfg(t, "r:"+port)
	m, f := newTestManager(t, cfg)
	f.set(func(f *fakeDriver) { f.listHangs = true })
	a := NewAnnouncer(m, cfg, staticLookup(map[string][]string{"r": {host}}), http.DefaultClient)

	for range 2 {
		start := time.Now()
		a.AnnounceOnce(testCtx(t))
		if took := time.Since(start); took < countTimeout || took > countTimeout+time.Second {
			t.Fatalf("round took %s, want about %s", took, countTimeout)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), FinalDrainTimeout)
	defer cancel()
	a.FinalDrain(ctx)

	posts := s.got()
	if len(posts) != 3 {
		t.Fatalf("posts = %d, want two rounds and the final drain", len(posts))
	}
	for i, p := range posts {
		if p.Draining != (i > 0) || p.Sessions != 0 {
			t.Fatalf("post %d: %+v, want 0 sessions, draining from the second slow round", i, p)
		}
	}
}
