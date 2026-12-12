package node

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/srtab/daiv-sandbox/internal/api"
)

func TestRoutesMatchOpenAPI(t *testing.T) {
	a := newAPI(t, Config{})
	var got []string
	for p := range a.h.patterns {
		method, path, _ := strings.Cut(p, " ")
		path = strings.ReplaceAll(path, "{$}", "")
		if strings.HasPrefix(path, "/-/node") || path == "/openapi.json" || path == "/docs" || path == "/redoc" {
			continue
		}
		got = append(got, method+" "+path)
	}
	var want []string
	for _, r := range api.Routes {
		want = append(want, r.Method+" "+r.Path)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("mux routes != api.Routes\ngot  %v\nwant %v", got, want)
	}
}

func TestDocsNeedNoKey(t *testing.T) {
	a := newAPI(t, Config{})
	for path, ctype := range map[string]string{
		"/openapi.json": "application/json",
		"/docs":         "text/html; charset=utf-8",
		"/redoc":        "text/html; charset=utf-8",
	} {
		resp, err := http.Get(a.url + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != ctype || len(body) == 0 {
			t.Errorf("%s: %d %q (%d bytes)", path, resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
		}
	}
}

func TestSlashRedirects(t *testing.T) {
	a := newAPI(t, Config{})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tc := range []struct{ method, path, status, location, resolved string }{
		{"POST", "/session/abc/seed?x=1", "307", "seed/?x=1", "/session/abc/seed/?x=1"},
		{"GET", "/-/health", "307", "health/", "/-/health/"},
		{"POST", "/session/abc/fs/read/?y=2", "307", "../read?y=2", "/session/abc/fs/read?y=2"},
		{"GET", "/docs/", "307", "../docs", "/docs"},
		{"POST", "/session/abc:1", "307", "./abc:1/", "/session/abc:1/"},
		{"POST", "/session/abc/fs/read", "", "", ""},
		{"POST", "/nope", "404", "", ""},
		{"POST", "/nope/", "404", "", ""},
	} {
		req, _ := http.NewRequest(tc.method, a.url+tc.path, strings.NewReader("{}"))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if tc.status == "" {
			if resp.StatusCode != 403 {
				t.Errorf("%s %s: %d, want the route (403 without a key)", tc.method, tc.path, resp.StatusCode)
			}
			continue
		}
		if got := strings.Fields(resp.Status)[0]; got != tc.status || resp.Header.Get("Location") != tc.location {
			t.Errorf("%s %s: %s %q, want %s %q", tc.method, tc.path, resp.Status, resp.Header.Get("Location"), tc.status, tc.location)
		}
		if tc.resolved != "" {
			assertResolves(t, "http://node.example/prefix"+tc.path, resp.Header.Get("Location"), "http://node.example/prefix"+tc.resolved)
		}
	}
}

func TestRedirectKeepsMethod(t *testing.T) {
	a := newAPI(t, Config{})
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, httptest.NewRequest("POST", "/session/abc/seed", nil))
	if rec.Code != http.StatusTemporaryRedirect {
		t.Errorf("status = %d, want 307", rec.Code)
	}
}

func assertResolves(t *testing.T, request, location, want string) {
	t.Helper()
	base, err := url.Parse(request)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	if got := base.ResolveReference(ref).String(); got != want {
		t.Errorf("%q against %q resolves to %q, want %q", location, request, got, want)
	}
}
