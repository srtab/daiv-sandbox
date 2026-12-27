package obs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"

	"github.com/srtab/daiv-sandbox/internal/obs"
)

type captureTransport struct {
	mu     sync.Mutex
	events []*sentry.Event
}

func (c *captureTransport) Configure(sentry.ClientOptions) {}
func (c *captureTransport) SendEvent(e *sentry.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}
func (c *captureTransport) Flush(time.Duration) bool              { return true }
func (c *captureTransport) FlushWithContext(context.Context) bool { return true }
func (c *captureTransport) Close()                                {}
func (c *captureTransport) captured() []*sentry.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*sentry.Event(nil), c.events...)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Len() int { return len(b.String()) }

const testDSN = "https://public@o0.ingest.sentry.io/1"

func setup(t *testing.T, o obs.Options) (*syncBuffer, *captureTransport) {
	t.Helper()
	buf := &syncBuffer{}
	tr := &captureTransport{}
	if o.Service == "" {
		o.Service = "sandboxd"
	}
	o.Writer = buf
	o.Transport = tr
	if o.SentryDSN == "" && o.Environment == "" {
		o.SentryDSN, o.Environment = testDSN, "production"
	}
	flush, err := obs.Setup(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		flush()
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	})
	return buf, tr
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo, "warning": slog.LevelWarn,
		"error": slog.LevelError, "CRITICAL": slog.LevelError, "INFO": slog.LevelInfo, "": slog.LevelInfo,
	} {
		got, err := obs.ParseLevel(in)
		if err != nil || got != want {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := obs.ParseLevel("loud"); err == nil {
		t.Error("ParseLevel(loud) must fail")
	}
}

func TestSetupWithoutDSNSendsNothing(t *testing.T) {
	buf := &bytes.Buffer{}
	tr := &captureTransport{}
	flush, err := obs.Setup(obs.Options{Service: "s", Writer: buf, Transport: tr, Environment: "production"})
	if err != nil {
		t.Fatal(err)
	}
	slog.Error("boom")
	flush()
	if n := len(tr.captured()); n != 0 {
		t.Fatalf("got %d events", n)
	}
	if !strings.Contains(buf.String(), "boom") {
		t.Errorf("error not logged: %q", buf.String())
	}
}

func TestSetupLocalEnvironmentSendsNothing(t *testing.T) {
	_, tr := setup(t, obs.Options{SentryDSN: testDSN, Environment: "local"})
	slog.Error("boom")
	if n := len(tr.captured()); n != 0 {
		t.Fatalf("got %d events", n)
	}
}

func TestErrorLogBecomesSentryEvent(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	slog.Error("reap failed", obs.SessionKey, "node-a.abc", "err", "boom")
	evs := tr.captured()
	if len(evs) != 1 {
		t.Fatalf("got %d events", len(evs))
	}
	e := evs[0]
	if e.Message != "reap failed" || e.Tags["session"] != "node-a.abc" ||
		e.Release != obs.Version || e.Environment != "production" {
		t.Errorf("unexpected event: msg=%q tags=%v release=%q env=%q", e.Message, e.Tags, e.Release, e.Environment)
	}
	if got := e.Contexts["log"]["err"]; got != "boom" {
		t.Errorf("err attribute missing from context: %v", e.Contexts)
	}
}

func TestWarningLogIsNotAnEvent(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	slog.Warn("careful")
	if n := len(tr.captured()); n != 0 {
		t.Fatalf("got %d events", n)
	}
}

func TestLogLineHasTimeLevelAndService(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	slog.Info("hello")
	for _, want := range []string{"time=", "level=INFO", "service=sandboxd"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %q in %q", want, buf.String())
		}
	}
}

func TestLevelFiltersDebug(t *testing.T) {
	buf, _ := setup(t, obs.Options{Level: slog.LevelInfo})
	slog.Debug("quiet")
	if buf.Len() != 0 {
		t.Errorf("debug line written: %q", buf.String())
	}
}

func TestStdlibLogGoesThroughSlog(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	log.Printf("x")
	if !strings.Contains(buf.String(), "level=INFO") || !strings.Contains(buf.String(), "msg=x") {
		t.Errorf("stdlib line not routed: %q", buf.String())
	}
}

func TestGoRecoversPanic(t *testing.T) {
	buf, tr := setup(t, obs.Options{})
	done := make(chan struct{})
	obs.Go("job", func() {
		defer close(done)
		panic("kaboom")
	})
	<-done
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), "stack=") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	out := buf.String()
	for _, want := range []string{"level=ERROR", "name=job", "kaboom", "stack="} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if n := len(tr.captured()); n != 1 {
		t.Errorf("got %d events", n)
	}
}

func TestSafeTurnsPanicIntoError(t *testing.T) {
	setup(t, obs.Options{})
	err := obs.Safe("copy", func() error { panic("x") })
	if err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("err = %v", err)
	}
}

func TestSafePassesErrorThrough(t *testing.T) {
	want := errors.New("plain")
	if got := obs.Safe("copy", func() error { return want }); !errors.Is(got, want) {
		t.Fatalf("err = %v", got)
	}
}

func TestRecoverAnswers500(t *testing.T) {
	buf, tr := setup(t, obs.Options{})
	h := obs.Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("bad") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != 500 {
		t.Errorf("status = %d", rec.Code)
	}
	if strings.Count(buf.String(), "level=ERROR") != 1 {
		t.Errorf("want one error line: %q", buf.String())
	}
	if n := len(tr.captured()); n != 1 {
		t.Errorf("got %d events", n)
	}
}

func TestRecoverRepanicsAbortHandler(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	h := obs.Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Errorf("recovered %v", v)
		}
		if strings.Contains(buf.String(), "level=ERROR") {
			t.Errorf("abort logged: %q", buf.String())
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
}

func serve(h http.Handler, method, target string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var ok = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

func TestAccessLogLine(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	serve(obs.AccessLog(ok), "GET", "/session/node-a.abc/fs/read")
	out := buf.String()
	for _, want := range []string{
		"level=INFO", "method=GET", "path=/session/node-a.abc/fs/read", "status=200", "duration_ms=", "session=node-a.abc",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Count(out, "\n") != 1 {
		t.Errorf("want one line: %q", out)
	}
}

func TestAccessLogSkipsHealth(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	serve(obs.AccessLog(ok), "GET", "/-/health/")
	if buf.Len() != 0 {
		t.Errorf("health logged: %q", buf.String())
	}
}

func TestAccessLogQuietPathsLogAtDebugUnlessTheyFail(t *testing.T) {
	buf, _ := setup(t, obs.Options{Level: slog.LevelDebug})
	status := http.StatusNoContent
	h := obs.AccessLogQuiet(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }), "/-/nodes/announce")
	serve(h, "POST", "/-/nodes/announce")
	if out := buf.String(); !strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "status=204") {
		t.Errorf("want DEBUG line: %q", out)
	}
	buf.Reset()
	serve(h, "POST", "/session/")
	if !strings.Contains(buf.String(), "level=INFO") {
		t.Errorf("other path: want INFO line: %q", buf.String())
	}
	for _, code := range []int{http.StatusForbidden, http.StatusUnprocessableEntity} {
		buf.Reset()
		status = code
		serve(h, "POST", "/-/nodes/announce")
		if out := buf.String(); strings.Contains(out, "level=DEBUG") || !strings.Contains(out, fmt.Sprintf("status=%d", code)) {
			t.Errorf("status %d: want a non-debug line: %q", code, out)
		}
	}
}

func TestAccessLog5xxIsWarnAndBreadcrumb(t *testing.T) {
	buf, tr := setup(t, obs.Options{})
	h := obs.AccessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	serve(h, "GET", "/session/x/")
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "status=503") {
		t.Errorf("want WARN line: %q", buf.String())
	}
	if n := len(tr.captured()); n != 0 {
		t.Fatalf("access log sent %d events", n)
	}
	sentry.CaptureMessage("probe")
	evs := tr.captured()
	if len(evs) != 1 || len(evs[0].Breadcrumbs) != 1 {
		t.Fatalf("want one breadcrumb on the next event, got %+v", evs)
	}
}

func TestAccessLogDropsQueryValues(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	serve(obs.AccessLog(ok), "DELETE", "/session/x/?force=true&token=abc")
	out := buf.String()
	if !strings.Contains(out, "query=force,token") {
		t.Errorf("query keys missing: %q", out)
	}
	for _, leak := range []string{"abc", "true"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked: %q", leak, out)
		}
	}
}

func TestSentryEventCarriesNoHeaders(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	h := obs.Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("bad") }))
	serve(h, "GET", "/x?token=tokencanary", "X-API-Key", "secret")
	evs := tr.captured()
	if len(evs) != 1 {
		t.Fatalf("got %d events", len(evs))
	}
	b, err := json.Marshal(evs[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"secret", "tokencanary"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("%q leaked into event: %s", leak, b)
		}
	}
}

func TestMiddlewareKeepsHijackAndFlush(t *testing.T) {
	setup(t, obs.Options{})
	result := make(chan error, 1)
	h := obs.AccessLog(obs.Recover(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if r.URL.Path == "/flush" {
			result <- rc.Flush()
			return
		}
		conn, _, err := rc.Hijack()
		if err == nil {
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
			conn.Close()
		}
		result <- err
	})))
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, path := range []string{"/flush", "/hijack"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if err := <-result; err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestLookupOrder(t *testing.T) {
	secrets := t.TempDir()
	old := obs.SecretsDir
	obs.SecretsDir = secrets
	t.Cleanup(func() { obs.SecretsDir = old })
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(label, wantValue string, wantFound, wantErr bool) {
		t.Helper()
		got, found, err := obs.Lookup("X")
		if got != wantValue || found != wantFound || (err != nil) != wantErr {
			t.Errorf("%s: got (%q, %v, %v), want (%q, %v, err=%v)", label, got, found, err, wantValue, wantFound, wantErr)
		}
	}
	t.Setenv("X", "")
	t.Setenv("X_FILE", "")

	check("nothing", "", false, false)

	write(filepath.Join(secrets, "x"), "file\r\n")
	check("secrets dir", "file", true, false)

	t.Setenv("X", "env")
	check("env wins over secrets dir", "env", true, false)

	other := filepath.Join(t.TempDir(), "other")
	write(other, "named\n")
	t.Setenv("X", "")
	t.Setenv("X_FILE", other)
	check("_FILE wins over secrets dir", "named", true, false)

	t.Setenv("X", "env")
	_, _, err := obs.Lookup("X")
	if err == nil || !strings.Contains(err.Error(), "X_FILE") || !strings.Contains(err.Error(), "X and") {
		t.Errorf("both set: %v", err)
	}

	t.Setenv("X", "")
	t.Setenv("X_FILE", filepath.Join(secrets, "missing"))
	if _, _, err := obs.Lookup("X"); err == nil {
		t.Error("unreadable _FILE must fail")
	}
}

func TestErrorValuesAndGroupsReachSentry(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	slog.Error("failed", "err", fmt.Errorf("wrap: %w", errors.New("root cause")), slog.Group("g", "k", "v"))
	evs := tr.captured()
	if len(evs) != 1 {
		t.Fatalf("got %d events", len(evs))
	}
	b, _ := json.Marshal(evs[0].Contexts["log"])
	for _, want := range []string{"wrap: root cause", `"g.k":"v"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in %s", want, b)
		}
	}
}

func TestPanicErrorValueReachesSentry(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	_ = obs.Safe("job", func() error { panic(errors.New("oops")) })
	evs := tr.captured()
	if len(evs) != 1 {
		t.Fatalf("got %d events", len(evs))
	}
	if b, _ := json.Marshal(evs[0].Contexts["log"]); !strings.Contains(string(b), "oops") {
		t.Errorf("panic text missing: %s", b)
	}
}

func TestConcurrentErrorsKeepTheirOwnSession(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	const n = 50
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("s%d", i)
			slog.Error("m-"+id, obs.SessionKey, id)
		}()
	}
	wg.Wait()
	evs := tr.captured()
	if len(evs) != n {
		t.Fatalf("got %d events", len(evs))
	}
	for _, e := range evs {
		id := strings.TrimPrefix(e.Message, "m-")
		if e.Tags["session"] != id || e.Contexts["log"]["session"] != id {
			t.Errorf("event %q carries tag %q / context %v", e.Message, e.Tags["session"], e.Contexts["log"]["session"])
		}
	}
}

func TestPanicsGroupByNameAndValueWithStacktrace(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	_ = obs.Safe("alpha", func() error { panic("one") })
	_ = obs.Safe("beta", func() error { panic(errors.New("two")) })
	evs := tr.captured()
	if len(evs) != 2 {
		t.Fatalf("got %d events", len(evs))
	}
	want := [][2]string{{"alpha", "one"}, {"beta", "two"}}
	for i, e := range evs {
		if len(e.Exception) != 1 || e.Exception[0].Type != want[i][0] || e.Exception[0].Value != want[i][1] {
			t.Fatalf("event %d exception = %+v, want %v", i, e.Exception, want[i])
		}
		if st := e.Exception[0].Stacktrace; st == nil || len(st.Frames) == 0 {
			t.Errorf("event %d has no stacktrace", i)
		}
		if _, ok := e.Contexts["log"]["trace"]; ok {
			t.Errorf("event %d: stacktrace leaked into the log context: %v", i, e.Contexts["log"])
		}
	}
}

func logFromA() { slog.Error("request failed", "error", errors.New("x")) }
func logFromB() { slog.Error("request failed", "error", fmt.Errorf("w: %w", os.ErrNotExist)) }

func TestErrorRecordsFingerprintByCallerAndErrorType(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	logFromA()
	logFromB()
	evs := tr.captured()
	if len(evs) != 2 {
		t.Fatalf("got %d events", len(evs))
	}
	fa, fb := evs[0].Fingerprint, evs[1].Fingerprint
	if len(fa) < 3 || len(fb) < 3 || fa[0] != "{{ default }}" || strings.Join(fa, "|") == strings.Join(fb, "|") {
		t.Fatalf("fingerprints do not separate call sites: %v vs %v", fa, fb)
	}
	if !strings.Contains(fa[1], "logFromA") || !strings.Contains(fb[1], "logFromB") {
		t.Errorf("caller missing from fingerprints: %v vs %v", fa, fb)
	}
}

type nilErr struct{ msg string }

func (e *nilErr) Error() string { return e.msg }

func TestTypedNilErrorAttributeDoesNotPanic(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	var e *nilErr
	slog.Error("failed", "err", e)
	if n := len(tr.captured()); n != 1 {
		t.Fatalf("got %d events", n)
	}
}

func TestRecoverPanicEventCarriesSession(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	h := obs.Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("bad") }))
	serve(h, "GET", "/session/node-a.abc/exec/")
	evs := tr.captured()
	if len(evs) != 1 || evs[0].Tags["session"] != "node-a.abc" {
		t.Fatalf("session tag missing: %+v", evs)
	}
}

func TestRecoverAbortsAfterHeadersAreWritten(t *testing.T) {
	setup(t, obs.Options{})
	srv := httptest.NewServer(obs.Recover(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		panic("late")
	})))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("truncated response looked complete")
	}
}

func TestNoPanicLooksLikeACompleteReply(t *testing.T) {
	setup(t, obs.Options{})
	replies := map[string]func(http.ResponseWriter){
		"nothing": func(http.ResponseWriter) {},
		"headers": func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) },
		"body":    func(w http.ResponseWriter) { _, _ = w.Write([]byte("partial")) },
		"flushed": func(w http.ResponseWriter) { _, _ = w.Write([]byte("partial")); w.(http.Flusher).Flush() },
		"large":   func(w http.ResponseWriter) { _, _ = w.Write(make([]byte, 1<<20)) },
		"declared": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
		},
	}
	panics := map[string]any{
		"text": "late", "error": errors.New("late"), "typed nil": (*nilErr)(nil), "abort": http.ErrAbortHandler,
	}
	chains := map[string]func(http.Handler) http.Handler{
		"recover":  obs.Recover,
		"sandboxd": func(h http.Handler) http.Handler { return obs.AccessLog(obs.Recover(h)) },
		"router":   func(h http.Handler) http.Handler { return obs.AccessLogQuiet(obs.Recover(h), "/") },
	}
	for chain, wrap := range chains {
		for wrote, reply := range replies {
			for kind, value := range panics {
				srv := httptest.NewServer(wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					reply(w)
					panic(value)
				})))
				resp, err := http.Get(srv.URL)
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				if err == nil && resp.StatusCode < http.StatusInternalServerError {
					t.Errorf("%s: a panic (%s) after writing %s looks like a complete %d", chain, kind, wrote, resp.StatusCode)
				}
				srv.Close()
			}
		}
	}
}

func groupKey(e *sentry.Event) string {
	key := e.Message + "|" + strings.Join(e.Fingerprint, "|")
	for _, x := range e.Exception {
		key += "|" + x.Type
		if x.Stacktrace != nil {
			for _, f := range x.Stacktrace.Frames {
				key += "|" + f.Function
			}
		}
	}
	return key
}

func logFromC(err error) { slog.Error("request failed", "error", err) }
func logFromD(err error) { slog.Error("request failed", "error", err) }
func panicIn(err error)  { _ = obs.Safe("job", func() error { panic(err) }) }
func panicAt(err error)  { _ = obs.Safe("job", func() error { panic(err) }) }

func TestErrorsGroupByOriginNotByValue(t *testing.T) {
	_, tr := setup(t, obs.Options{})
	origins := map[string]func(id int){
		"log, plain error":         func(id int) { logFromC(fmt.Errorf("session %d", id)) },
		"log, path error":          func(id int) { logFromC(fmt.Errorf("session %d: %w", id, &os.PathError{Err: syscall.ENOENT})) },
		"log, elsewhere":           func(id int) { logFromD(fmt.Errorf("session %d", id)) },
		"panic":                    func(id int) { panicIn(fmt.Errorf("session %d", id)) },
		"panic, elsewhere":         func(id int) { panicAt(fmt.Errorf("session %d", id)) },
		"panic, another goroutine": func(id int) { _ = obs.Safe("other", func() error { panic(id) }) },
	}
	seen := map[string]string{}
	for origin, fail := range origins {
		fail(1)
		fail(2)
		evs := tr.captured()
		first, second := groupKey(evs[len(evs)-2]), groupKey(evs[len(evs)-1])
		if first != second {
			t.Errorf("%s: another value makes another group:\n%s\n%s", origin, first, second)
		}
		if other, ok := seen[first]; ok {
			t.Errorf("%q and %q share a group: %s", origin, other, first)
		}
		seen[first] = origin
	}
}

func TestAccessLogMarksAbortedRequests(t *testing.T) {
	buf, _ := setup(t, obs.Options{})
	h := obs.AccessLog(obs.Recover(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("late")
	})))
	func() {
		defer func() {
			if v := recover(); v != http.ErrAbortHandler {
				t.Errorf("recovered %v", v)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/session/x/", nil))
	}()
	var line string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "msg=request") {
			line = l
		}
	}
	for _, want := range []string{"level=WARN", "aborted=true", "status=200"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
}
