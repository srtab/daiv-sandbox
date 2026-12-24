package node

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const testKey = "test-key"

type apiRig struct {
	t   *testing.T
	h   *handler
	m   *Manager
	f   *fakeDriver
	url string
}

func newAPI(t *testing.T, cfg Config) *apiRig {
	t.Helper()
	m, f := newTestManager(t, cfg)
	return serveAPI(t, m, f)
}

func serveAPI(t *testing.T, m *Manager, f *fakeDriver) *apiRig {
	t.Helper()
	cfg := m.cfg
	cfg.APIKey = testKey
	h := newHandler(m, cfg)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &apiRig{t: t, h: h, m: m, f: f, url: srv.URL}
}

type form struct {
	ctype string
	data  []byte
}

type part struct {
	field string
	data  []byte
}

func multipartForm(t *testing.T, parts ...part) form {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, p := range parts {
		fw, err := w.CreateFormFile(p.field, p.field+".tar")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(p.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return form{ctype: w.FormDataContentType(), data: b.Bytes()}
}

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[name])), ModTime: time.Unix(1_600_000_000, 0)}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type reqOpt func(*http.Request)

// withKey sends key under a lower-case header name; "" sends none.
func withKey(key string) reqOpt {
	return func(r *http.Request) {
		r.Header.Del("X-Api-Key")
		delete(r.Header, "x-api-key")
		if key != "" {
			r.Header["x-api-key"] = []string{key}
		}
	}
}

func withContext(ctx context.Context) reqOpt {
	return func(r *http.Request) { *r = *r.WithContext(ctx) }
}

func (a *apiRig) send(method, path string, body any, opts ...reqOpt) (int, []byte) {
	a.t.Helper()
	var rd io.Reader
	ctype := ""
	switch b := body.(type) {
	case nil:
	case string:
		rd, ctype = strings.NewReader(b), "application/json"
	case form:
		rd, ctype = bytes.NewReader(b.data), b.ctype
	default:
		data, err := json.Marshal(b)
		if err != nil {
			a.t.Fatal(err)
		}
		rd, ctype = bytes.NewReader(data), "application/json"
	}
	req, err := http.NewRequestWithContext(testCtx(a.t), method, a.url+path, rd)
	if err != nil {
		a.t.Fatal(err)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	withKey(testKey)(req)
	for _, o := range opts {
		o(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func (a *apiRig) expect(status int, method, path string, body any, opts ...reqOpt) []byte {
	a.t.Helper()
	got, raw := a.send(method, path, body, opts...)
	if got != status {
		a.t.Fatalf("%s %s = %d %s, want %d", method, path, got, raw, status)
	}
	return raw
}

func (a *apiRig) createSession(req api.StartSessionRequest) string {
	a.t.Helper()
	if req.BaseImage == "" {
		req.BaseImage = "alpine:latest"
	}
	resp := decode[api.StartSessionResponse](a.t, a.expect(http.StatusOK, "POST", "/session/", req))
	if !strings.HasPrefix(resp.SessionID, "node-a.") {
		a.t.Fatalf("session id %q", resp.SessionID)
	}
	return resp.SessionID
}

func (a *apiRig) cid(id string) string {
	a.t.Helper()
	_, cid, err := sessionid.Parse(id)
	if err != nil {
		a.t.Fatal(err)
	}
	return cid
}

func (a *apiRig) run(id string, req api.RunRequest) []api.RunResult {
	a.t.Helper()
	return decode[api.RunResponse](a.t, a.expect(http.StatusOK, "POST", "/session/"+id+"/", req)).Results
}

func (a *apiRig) readFile(id, path string) api.FsReadResponse {
	a.t.Helper()
	return decode[api.FsReadResponse](a.t, a.expect(http.StatusOK, "POST", "/session/"+id+"/fs/read", api.FsReadRequest{Path: path, Limit: readLimit}))
}

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	return v
}

func detailOf(t *testing.T, raw []byte) any {
	t.Helper()
	return decode[struct {
		Detail any `json:"detail"`
	}](t, raw).Detail
}

func validationMsg(t *testing.T, raw []byte) (loc []any, msg string) {
	t.Helper()
	items, ok := detailOf(t, raw).([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("422 detail %s is not a validation list", raw)
	}
	item, _ := items[0].(map[string]any)
	loc, _ = item["loc"].([]any)
	msg, _ = item["msg"].(string)
	return loc, msg
}

func TestStatusContract(t *testing.T) {
	cfg := testConfig()
	cfg.LockWait = 100 * time.Millisecond
	a := newAPI(t, cfg)
	id := a.createSession(api.StartSessionRequest{})
	seeded := a.createSession(api.StartSessionRequest{})
	a.expect(http.StatusOK, "POST", "/session/"+seeded+"/seed/", multipartForm(t, part{"repo_archive", tarOf(t, map[string]string{"a": "1"})}))
	unknown := sessionid.Format("node-a", randomContainerID())
	run := api.RunRequest{Commands: []string{"true"}}
	read := api.FsReadRequest{Path: "/workspace/repo/missing.txt", Limit: readLimit}
	allow := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow"}}
	deny := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny"}}
	notFound := "Session not found or already closed"

	cases := []struct {
		name         string
		method, path string
		body         any
		opts         []reqOpt
		status       int
		detail       any
	}{
		{"missing key", "POST", "/session/", api.StartSessionRequest{BaseImage: "img"}, []reqOpt{withKey("")}, 403, "API Key header is missing"},
		{"bad key", "POST", "/session/" + id + "/", run, []reqOpt{withKey("nope")}, 403, "Invalid API Key"},
		{"bad key on delete", "DELETE", "/session/" + id + "/", nil, []reqOpt{withKey("nope")}, 403, "Invalid API Key"},
		{"bad key on fs", "POST", "/session/" + id + "/fs/read", read, []reqOpt{withKey("nope")}, 403, "Invalid API Key"},
		{"unknown session run", "POST", "/session/" + unknown + "/", run, nil, 404, notFound},
		{"unknown session get", "GET", "/session/" + unknown + "/", nil, nil, 404, notFound},
		{"unknown session fs", "POST", "/session/" + unknown + "/fs/read", read, nil, 404, notFound},
		{"unknown session exec", "POST", "/session/" + unknown + "/exec/", api.ExecStartRequest{Command: "true"}, nil, 404, notFound},
		{"unknown session seed", "POST", "/session/" + unknown + "/seed/", multipartForm(t, part{"repo_archive", tarOf(t, nil)}), nil, 404, notFound},
		{"malformed session id", "GET", "/session/not-an-id/", nil, nil, 404, notFound},
		{"unknown session egress", "PUT", "/session/" + unknown + "/egress/", allow, nil, 404, "Session not found"},
		{"delete unknown session", "DELETE", "/session/" + unknown + "/", nil, nil, 204, nil},
		{"egress refresh without egress", "PUT", "/session/" + id + "/egress/", allow, nil, 409, "Session has no egress proxy; nothing to refresh"},
		{"egress without CA", "POST", "/session/", api.StartSessionRequest{BaseImage: "img", Egress: &allow}, nil, 400,
			"egress requires the egress proxy, which is not configured on this deployment"},
		{"second seed", "POST", "/session/" + seeded + "/seed/", multipartForm(t, part{"repo_archive", tarOf(t, map[string]string{"b": "2"})}), nil, 409, "Session already seeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, raw := a.send(tc.method, tc.path, tc.body, tc.opts...)
			if got != tc.status {
				t.Fatalf("status %d %s, want %d", got, raw, tc.status)
			}
			if tc.detail != nil {
				if d := detailOf(t, raw); d != tc.detail {
					t.Fatalf("detail %q, want %q", d, tc.detail)
				}
			}
		})
	}

	t.Run("deny-default without rules", func(t *testing.T) {
		for _, raw := range [][]byte{
			a.expect(422, "POST", "/session/", api.StartSessionRequest{BaseImage: "img", Egress: &deny}),
			a.expect(422, "PUT", "/session/"+unknown+"/egress/", deny),
		} {
			if _, msg := validationMsg(t, raw); !strings.Contains(msg, api.ErrPermitsNothing.Error()) {
				t.Fatalf("422 message %q", msg)
			}
		}
	})

	t.Run("malformed bodies", func(t *testing.T) {
		if loc, _ := validationMsg(t, a.expect(422, "POST", "/session/"+id+"/", `{"fail_fast": true}`)); !slices.Equal(loc, []any{"body", "commands"}) {
			t.Fatalf("missing commands: loc %v", loc)
		}
		a.expect(422, "POST", "/session/"+id+"/", `{"commands": [`)
		a.expect(422, "POST", "/session/"+id+"/", `{"commands": ["true"], "timeout": -1}`)
		a.expect(422, "POST", "/session/", `{}`)
		a.expect(422, "POST", "/session/"+id+"/fs/read", `{"path": "/workspace/repo/x", "limit": 0}`)
		a.expect(422, "DELETE", "/session/"+id+"/?force=maybe", nil)
	})

	t.Run("fs outcome in a 200 body", func(t *testing.T) {
		rd := a.readFile(id, "/workspace/repo/missing.txt")
		if rd.Error == nil || rd.Error.Code != api.FsNotFound {
			t.Fatalf("fs/read of a missing file = %+v", rd)
		}
	})

	t.Run("busy", func(t *testing.T) {
		release, err := a.h.m.locks.Acquire(testCtx(t), id, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		for _, r := range []struct {
			method, path string
			body         any
		}{
			{"POST", "/session/" + id + "/", run},
			{"GET", "/session/" + id + "/", nil},
			{"DELETE", "/session/" + id + "/", nil},
			{"PUT", "/session/" + id + "/egress/", allow},
			{"POST", "/session/" + id + "/fs/read", read},
			{"POST", "/session/" + id + "/exec/", api.ExecStartRequest{Command: "true"}},
			{"GET", "/session/" + id + "/exec/x", nil},
			{"POST", "/session/" + id + "/seed/", multipartForm(t, part{"repo_archive", tarOf(t, nil)})},
		} {
			if d := detailOf(t, a.expect(409, r.method, r.path, r.body)); d != "Session is busy" {
				t.Fatalf("%s %s: detail %q", r.method, r.path, d)
			}
		}
	})

	t.Run("driver unavailable", func(t *testing.T) {
		victim := a.createSession(api.StartSessionRequest{})
		a.f.set(func(f *fakeDriver) { f.attachErr = fmt.Errorf("%w: attach exited 1", driver.ErrUnavailable) })
		defer a.f.set(func(f *fakeDriver) { f.attachErr = nil })
		a.f.drop(a.cid(victim))
		raw := a.expect(503, "POST", "/session/"+victim+"/fs/ls", api.FsLsRequest{Path: "/workspace"})
		if d := detailOf(t, raw); d != fmt.Sprintf("Session '%s' could not be reached", victim) {
			t.Fatalf("503 detail %q", d)
		}
	})
}

func TestSessionLifecycle(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	cid := a.cid(id)
	starts := func() int { return a.f.read(func(f *fakeDriver) int { return f.starts }) }

	a.expect(204, "GET", "/session/"+id+"/", nil)
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if a.f.container(cid).running {
		t.Fatal("DELETE left the sandbox running")
	}
	before := starts()
	a.expect(204, "DELETE", "/session/"+id+"/?force=false", nil)
	if starts() != before {
		t.Fatal("DELETE restarted a stopped sandbox")
	}

	a.expect(204, "GET", "/session/"+id+"/", nil)
	if !a.f.container(cid).running || starts() != before+1 {
		t.Fatal("GET did not restart the stopped sandbox")
	}

	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	ls := decode[api.FsLsResponse](t, a.expect(200, "POST", "/session/"+id+"/fs/ls", api.FsLsRequest{Path: "/workspace"}))
	if len(ls.Entries) != 4 {
		t.Fatalf("fs/ls on a stopped session = %+v", ls)
	}
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if res := a.run(id, api.RunRequest{Commands: []string{"echo back"}}); len(res) != 1 || res[0].Output != "back\n" {
		t.Fatalf("run on a stopped session = %+v", res)
	}

	a.expect(204, "DELETE", "/session/"+id+"/?force=true", nil)
	if a.f.container(cid) != nil {
		t.Fatal("DELETE ?force=true kept the sandbox")
	}
	a.expect(404, "GET", "/session/"+id+"/", nil)
}

func TestRunSemantics(t *testing.T) {
	cfg := testConfig()
	cfg.CommandTimeout = time.Second
	a := newAPI(t, cfg)
	id := a.createSession(api.StartSessionRequest{})

	res := a.run(id, api.RunRequest{Commands: []string{"echo a", "false", "echo c"}, FailFast: true})
	if len(res) != 2 || res[0] != (api.RunResult{Command: "echo a", Output: "a\n"}) ||
		res[1] != (api.RunResult{Command: "false", ExitCode: 1}) {
		t.Fatalf("fail_fast results %+v", res)
	}
	if res := a.run(id, api.RunRequest{Commands: []string{"echo a", "false", "echo c"}}); len(res) != 3 || res[2].Output != "c\n" {
		t.Fatalf("results without fail_fast %+v", res)
	}

	one := 1
	raw := a.expect(200, "POST", "/session/"+id+"/", api.RunRequest{Commands: []string{"echo before; sleep 5", "echo later"}, Timeout: &one})
	var shape struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(raw, &shape); err != nil || len(shape.Results) != 1 {
		t.Fatalf("timeout results %s", raw)
	}
	if keys := slices.Sorted(maps.Keys(shape.Results[0])); !slices.Equal(keys, []string{"command", "exit_code", "output", "timed_out"}) {
		t.Fatalf("result keys %v", keys)
	}
	timedOut := decode[api.RunResponse](t, raw).Results[0]
	if timedOut.ExitCode != 124 || !timedOut.TimedOut || timedOut.Output != "before\nCommand timed out after 1s and was killed." {
		t.Fatalf("timed-out result %+v", timedOut)
	}

	if res := a.run(id, api.RunRequest{Commands: []string{"sleep 5"}}); len(res) != 1 || !res[0].TimedOut {
		t.Fatalf("server default timeout not applied: %+v", res)
	}

	if res := a.run(id, api.RunRequest{Commands: []string{"echo hi > cwd.txt"}}); res[0].ExitCode != 0 {
		t.Fatalf("write in cwd: %+v", res)
	}
	if rd := a.readFile(id, "/workspace/repo/cwd.txt"); rd.Content == nil || *rd.Content != "hi" {
		t.Fatalf("command did not run in /workspace/repo: %+v", rd)
	}

	if res := a.run(id, api.RunRequest{Commands: []string{"false | true"}}); res[0].ExitCode != 1 {
		t.Fatalf("pipefail: %+v", res)
	}

	if raw := a.expect(200, "POST", "/session/"+id+"/", api.RunRequest{Commands: []string{}}); strings.TrimSpace(string(raw)) != `{"results":[]}` {
		t.Fatalf("empty run = %s", raw)
	}
}

func TestCommandEnv(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	a := serveAPI(t, rig.m, rig.f)
	plain := a.createSession(api.StartSessionRequest{})
	withEgress := a.createSession(api.StartSessionRequest{Egress: allowAll()})
	printEnv := `echo "$HOME|$XDG_CACHE_HOME|$XDG_CONFIG_HOME|$XDG_STATE_HOME|$XDG_DATA_HOME|$HTTPS_PROXY"`
	home := "/home/daiv-sandbox|/home/daiv-sandbox/.cache|/home/daiv-sandbox/.config|" +
		"/home/daiv-sandbox/.local/state|/home/daiv-sandbox/.local/share|"

	for id, want := range map[string]string{plain: home + "\n", withEgress: home + "http://127.0.0.1:3128\n"} {
		if res := a.run(id, api.RunRequest{Commands: []string{printEnv}}); res[0].Output != want {
			t.Errorf("run env %q, want %q", res[0].Output, want)
		}
		started := decode[api.ExecStartResponse](t, a.expect(200, "POST", "/session/"+id+"/exec/", api.ExecStartRequest{Command: printEnv}))
		st := decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+started.ExecID+"?wait=5", nil))
		if st.Output != want {
			t.Errorf("exec env %q, want %q", st.Output, want)
		}
	}
}

func TestRunKilledOnDisconnect(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	root := a.f.container(a.cid(id)).root
	ctx, cancel := context.WithCancel(testCtx(t))
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := api.RunRequest{Commands: []string{"echo up > started; sleep 2; echo late > late"}}
		data, _ := json.Marshal(req)
		r, _ := http.NewRequestWithContext(ctx, "POST", a.url+"/session/"+id+"/", bytes.NewReader(data))
		withKey(testKey)(r)
		if resp, err := http.DefaultClient.Do(r); err == nil {
			resp.Body.Close()
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(root, "repo", "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never started")
		}
	}
	cancel()
	<-done
	a.expect(204, "GET", "/session/"+id+"/", nil)
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(filepath.Join(root, "repo", "late")); err == nil {
		t.Fatal("the command kept running after its client went away")
	}
}

func TestSeedMultipart(t *testing.T) {
	a := newAPI(t, testConfig())
	repo := tarOf(t, map[string]string{"README.md": "hi", "src/main.go": "package main"})
	skills := gzipped(t, tarOf(t, map[string]string{"s/SKILL.md": "skill"}))
	junk := bytes.Repeat([]byte("x"), 4096)
	seedPath := func(id string) string { return "/session/" + id + "/seed/" }
	noArchive := "At least one of repo_archive, skills_archive or repos_archive must be provided"

	id := a.createSession(api.StartSessionRequest{})
	note := part{"note", []byte("ignored")}
	raw := a.expect(200, "POST", seedPath(id), multipartForm(t, note, part{"skills_archive", skills}, part{"repo_archive", repo}))
	if got := decode[api.SeedSessionResponse](t, raw).Seeded; !slices.Equal(got, []string{"repo", "skills"}) {
		t.Fatalf("seeded %v", got)
	}
	ls := decode[api.FsLsResponse](t, a.expect(200, "POST", "/session/"+id+"/fs/ls", api.FsLsRequest{Path: "/workspace/repo"}))
	var paths []string
	for _, e := range ls.Entries {
		paths = append(paths, e.Path)
	}
	if slices.Sort(paths); !slices.Equal(paths, []string{"/workspace/repo/README.md", "/workspace/repo/src"}) {
		t.Fatalf("fs/ls /workspace/repo = %v", paths)
	}
	if rd := a.readFile(id, "/workspace/skills/s/SKILL.md"); rd.Content == nil || *rd.Content != "skill" {
		t.Fatalf("skills not seeded: %+v", rd)
	}

	fresh := a.createSession(api.StartSessionRequest{})
	for _, body := range []form{multipartForm(t), multipartForm(t, note)} {
		if d := detailOf(t, a.expect(422, "POST", seedPath(fresh), body)); d != noArchive {
			t.Fatalf("no archive: detail %q", d)
		}
	}
	unknown := sessionid.Format("node-a", randomContainerID())
	if d := detailOf(t, a.expect(422, "POST", seedPath(unknown), multipartForm(t))); d != noArchive {
		t.Fatalf("no archive on an unknown session: detail %q", d)
	}
	if d := detailOf(t, a.expect(422, "POST", seedPath(fresh), `{"repo_archive": "x"}`)); d != noArchive {
		t.Fatalf("non-multipart body: detail %q", d)
	}

	d, _ := detailOf(t, a.expect(422, "POST", seedPath(fresh), multipartForm(t, part{"repo_archive", junk}))).(string)
	if !strings.HasPrefix(d, "repo_archive is invalid: ") {
		t.Fatalf("invalid archive: detail %q", d)
	}
	d, _ = detailOf(t, a.expect(422, "POST", seedPath(fresh), multipartForm(t, part{"repo_archive", repo}, part{"skills_archive", junk}))).(string)
	if !strings.HasPrefix(d, "skills_archive is invalid: ") {
		t.Fatalf("invalid second archive: detail %q", d)
	}
	a.expect(422, "POST", seedPath(fresh), multipartForm(t, part{"repo_archive", repo}, part{"repo_archive", repo}))
	raw = a.expect(200, "POST", seedPath(fresh), multipartForm(t, part{"repos_archive", tarOf(t, map[string]string{"lib/x.py": "x"})},
		part{"repo_archive", repo}, part{"skills_archive", skills}))
	if got := decode[api.SeedSessionResponse](t, raw).Seeded; !slices.Equal(got, []string{"repo", "skills", "repos"}) {
		t.Fatalf("retry seeded %v", got)
	}
	if rd := a.readFile(fresh, "/workspace/repos/lib/x.py"); rd.Content == nil || *rd.Content != "x" {
		t.Fatalf("repos not seeded: %+v", rd)
	}
	a.expect(409, "POST", seedPath(fresh), multipartForm(t, part{"repo_archive", repo}))
}

func TestWriteResponseOk(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	write := api.FsWriteRequest{Path: "/workspace/repo/new.txt", Content: []byte("hello")}
	raw := a.expect(200, "POST", "/session/"+id+"/fs/write", write)
	if strings.TrimSpace(string(raw)) != `{"error":null,"ok":true}` {
		t.Fatalf("fs/write body %s", raw)
	}
	if rd := a.readFile(id, write.Path); rd.Content == nil || *rd.Content != "hello" {
		t.Fatalf("fs/read after write = %+v", rd)
	}
	again := decode[map[string]any](t, a.expect(200, "POST", "/session/"+id+"/fs/write", write))
	if again["ok"] != false || again["error"].(map[string]any)["code"] != string(api.FsAlreadyExists) {
		t.Fatalf("second write = %v", again)
	}
	raw = a.expect(200, "POST", "/session/"+id+"/fs/write", map[string]string{"path": "/workspace/repo/b.txt", "content": base64.StdEncoding.EncodeToString([]byte("b"))})
	if strings.TrimSpace(string(raw)) != `{"error":null,"ok":true}` {
		t.Fatalf("fs/write without mode: %s", raw)
	}
}

func TestFsEndpoints(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	fs := func(op string, req any) map[string]any {
		t.Helper()
		return decode[map[string]any](t, a.expect(200, "POST", "/session/"+id+"/fs/"+op, req))
	}
	fs("write", api.FsWriteRequest{Path: "/workspace/repo/a.py", Content: []byte("one\ntwo\n")})

	if got := fs("grep", api.FsGrepRequest{Pattern: "tw", Path: "/workspace/repo"}); got["error"] != nil || len(got["matches"].([]any)) != 1 {
		t.Fatalf("grep = %v", got)
	}
	if got := fs("glob", api.FsGlobRequest{Pattern: "*.py", Path: "/workspace/repo"}); got["error"] != nil || len(got["matches"].([]any)) != 1 {
		t.Fatalf("glob = %v", got)
	}
	if got := fs("edit", api.FsEditRequest{Path: "/workspace/repo/a.py", Old: "two", New: "three"}); got["occurrences"] != 1.0 {
		t.Fatalf("edit = %v", got)
	}
	if got := fs("read", api.FsReadRequest{Path: "/workspace/repo/a.py", Limit: 1}); got["content"] != "one" || got["total_lines"] != 2.0 {
		t.Fatalf("read with limit = %v", got)
	}
	if got := fs("delete", api.FsDeleteRequest{Path: "/workspace/repo/a.py"}); got["removed"] != true || got["ok"] != true {
		t.Fatalf("delete = %v", got)
	}

	for op, list := range map[string]string{"ls": "entries", "grep": "matches", "glob": "matches"} {
		got := fs(op, map[string]string{"path": "/workspace/nope", "pattern": "x"})
		if entries, ok := got[list].([]any); !ok || len(entries) != 0 || got["error"] == nil {
			t.Fatalf("%s on a missing dir = %v; want %s [] and an error", op, got, list)
		}
	}
	if got := fs("ls", api.FsLsRequest{Path: "/etc"}); got["error"].(map[string]any)["code"] != string(api.FsInvalidPath) {
		t.Fatalf("ls outside /workspace = %v", got)
	}
	a.expect(404, "POST", "/session/"+id+"/fs/chmod", api.FsLsRequest{Path: "/workspace"})
}

func TestExecEndpoints(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	started := decode[api.ExecStartResponse](t, a.expect(200, "POST", "/session/"+id+"/exec/", api.ExecStartRequest{Command: "sleep 0.2; echo y"}))
	if started.ExecID == "" {
		t.Fatal("no exec_id")
	}
	st := decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+started.ExecID+"?wait=2", nil))
	if st.ExecID != started.ExecID || st.State != "exited" || st.Output != "y\n" || st.ExitCode == nil || *st.ExitCode != 0 || st.TimedOut {
		t.Fatalf("exec status %+v", st)
	}

	one := 1
	started = decode[api.ExecStartResponse](t, a.expect(200, "POST", "/session/"+id+"/exec/", api.ExecStartRequest{Command: "sleep 5", Timeout: &one}))
	running := decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+started.ExecID, nil))
	if running.State != "running" || running.ExitCode != nil {
		t.Fatalf("exec status without wait %+v", running)
	}
	st = decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+started.ExecID+"?wait=5", nil))
	if st.State != "exited" || !st.TimedOut || *st.ExitCode != 124 {
		t.Fatalf("timed-out exec %+v", st)
	}

	if d := detailOf(t, a.expect(404, "GET", "/session/"+id+"/exec/nope", nil)); d != "Exec not found" {
		t.Fatalf("unknown exec detail %q", d)
	}
	a.expect(422, "GET", "/session/"+id+"/exec/"+started.ExecID+"?wait=soon", nil)
	a.expect(422, "POST", "/session/"+id+"/exec/", `{}`)
}

func TestNodeStatus(t *testing.T) {
	cfg := testConfig()
	cfg.Clocksource, cfg.ClockWarning = "hpet", "bad clock"
	cfg.Runtime = "runsc"
	a := newAPI(t, cfg)
	id := a.createSession(api.StartSessionRequest{})
	a.createSession(api.StartSessionRequest{})
	status := func(sessions int) {
		t.Helper()
		st := decode[api.NodeStatus](t, a.expect(200, "GET", "/-/node/", nil, withKey("")))
		if st.Node != "node-a" || st.Sessions != sessions || st.Goroutines <= 0 || st.RSSBytes <= 0 {
			t.Fatalf("node status %+v, want %d sessions", st, sessions)
		}
		if st.Runtime != "runsc" {
			t.Fatalf("node status runtime %q", st.Runtime)
		}
		if st.Clocksource != "hpet" || st.ClockWarning != "bad clock" {
			t.Fatalf("node status clock %+v", st)
		}
	}
	status(2)
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	status(1)
	a.expect(204, "GET", "/session/"+id+"/", nil)
	status(2)
	for path, want := range map[string]string{
		"/-/health/":       `{"status":"ok"}`,
		"/-/version/":      `{"version":"dev"}`,
		"/-/capabilities/": `{"browser":false}`,
	} {
		if raw := a.expect(200, "GET", path, nil, withKey("")); strings.TrimSpace(string(raw)) != want {
			t.Errorf("%s = %s, want %s", path, raw, want)
		}
	}
}

func TestEgressRefresh(t *testing.T) {
	rig := newEgressRig(t, "127.0.0.1:1")
	a := serveAPI(t, rig.m, rig.f)
	id := a.createSession(api.StartSessionRequest{Egress: allowAll()})
	only := api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny", Rules: []api.EgressRule{{Host: "example.com"}}}}
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	before := a.f.read(func(f *fakeDriver) int { return f.starts })
	a.expect(204, "PUT", "/session/"+id+"/egress/", only)
	if a.f.read(func(f *fakeDriver) int { return f.starts }) != before {
		t.Fatal("PUT egress restarted a stopped sandbox")
	}
	ev, ok := rig.store.Get(id)
	if !ok || !ev.Evaluate("example.com", "GET", nil).Allow || ev.Evaluate("other.example", "GET", nil).Allow {
		t.Fatal("PUT egress did not replace the policy")
	}
}

func timeoutExec(t *testing.T, a *apiRig, id, cmd string, timeout int) string {
	t.Helper()
	req := api.ExecStartRequest{Command: cmd, Timeout: &timeout}
	return decode[api.ExecStartResponse](t, a.expect(200, "POST", "/session/"+id+"/exec/", req)).ExecID
}

func TestRunTimeoutEnforcedByNode(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	one := 1
	start := time.Now()
	res := a.run(id, api.RunRequest{Commands: []string{"sleep 30"}, Timeout: &one})
	if len(res) != 1 || !res[0].TimedOut || res[0].ExitCode != 124 || time.Since(start) > 10*time.Second {
		t.Fatalf("run = %+v after %v", res, time.Since(start))
	}
}

func TestExecTimeoutEnforcedByNode(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	start := time.Now()
	execID := timeoutExec(t, a, id, "sleep 30", 1)
	st := decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+execID+"?wait=15", nil))
	if st.State != "exited" || !st.TimedOut || *st.ExitCode != 124 || time.Since(start) > 10*time.Second {
		t.Fatalf("exec %+v after %v", st, time.Since(start))
	}
}

func TestFinishedCommandNotMarkedTimedOut(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	execID := timeoutExec(t, a, id, "true", 1)
	time.Sleep(1500 * time.Millisecond)
	st := decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+execID, nil))
	if st.TimedOut || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Fatalf("exec %+v", st)
	}
}

func TestTimeoutTimersDroppedWithSession(t *testing.T) {
	a := newAPI(t, testConfig())
	timers := func(id string) int {
		a.m.mu.Lock()
		defer a.m.mu.Unlock()
		return len(a.m.timers[id])
	}
	id := a.createSession(api.StartSessionRequest{})
	timeoutExec(t, a, id, "sleep 30", 5)
	if timers(id) != 1 {
		t.Fatalf("timers = %d, want 1", timers(id))
	}
	a.expect(204, "DELETE", "/session/"+id+"/", nil)
	if timers(id) != 0 {
		t.Fatalf("timers after stop = %d", timers(id))
	}
	a.expect(204, "GET", "/session/"+id+"/", nil)
	timeoutExec(t, a, id, "sleep 30", 5)
	a.expect(204, "DELETE", "/session/"+id+"/?force=true", nil)
	if timers(id) != 0 {
		t.Fatalf("timers after force delete = %d", timers(id))
	}
	if err := a.m.timeoutKill(id, "gone"); err != nil {
		t.Fatalf("timeoutKill on a removed session: %v", err)
	}
}

func TestHugeTimeoutDoesNotFireAtOnce(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	execID := timeoutExec(t, a, id, "sleep 1; true", 10000000000)
	st := decode[api.ExecStatus](t, a.expect(200, "GET", "/session/"+id+"/exec/"+execID+"?wait=10", nil))
	if st.State != "exited" || st.TimedOut || *st.ExitCode != 0 {
		t.Fatalf("exec %+v", st)
	}
}

func TestFsReadBodies(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	write := func(path string, content []byte) {
		t.Helper()
		a.expect(200, "POST", "/session/"+id+"/fs/write", api.FsWriteRequest{Path: path, Content: content})
	}
	read := func(path string, offset int) api.FsReadResponse {
		t.Helper()
		return decode[api.FsReadResponse](t, a.expect(200, "POST", "/session/"+id+"/fs/read", api.FsReadRequest{Path: path, Offset: offset, Limit: readLimit}))
	}
	text := "say \"hi\" \\ there\nl2 l3 \x00 end\n"
	write("/workspace/repo/text.txt", []byte(text))
	bin := bytes.Repeat([]byte{0xff, 0x00}, agent.ReadMaxBytes/2)
	write("/workspace/repo/bin.dat", bin)
	write("/workspace/repo/empty.txt", []byte{})

	rd := read("/workspace/repo/text.txt", 0)
	if rd.Content == nil || *rd.Content != "say \"hi\" \\ there\nl2\nl3 \x00 end" || *rd.Encoding != "utf-8" || *rd.TotalLines != 3 || *rd.EndLine != 3 || rd.Truncated || rd.Error != nil {
		t.Fatalf("text read = %+v", rd)
	}
	rd = read("/workspace/repo/bin.dat", 0)
	got, err := base64.StdEncoding.DecodeString(*rd.Content)
	if err != nil || !bytes.Equal(got, bin) || *rd.Encoding != "base64" || rd.TotalLines != nil || rd.EndLine != nil || rd.Truncated || rd.Error != nil {
		t.Fatalf("binary read = %+v, decode err %v", rd.Encoding, err)
	}
	rd = read("/workspace/repo/empty.txt", 0)
	if rd.Content == nil || !strings.HasPrefix(*rd.Content, "System reminder") || *rd.Encoding != "utf-8" || rd.TotalLines != nil || rd.Error != nil {
		t.Fatalf("empty read = %+v", rd)
	}
	for path, want := range map[string]api.FsErrorCode{
		"/workspace/repo/missing": api.FsNotFound,
		"/workspace/repo":         api.FsIsADirectory,
	} {
		rd = read(path, 0)
		if rd.Content != nil || rd.Encoding != nil || rd.TotalLines != nil || rd.Error == nil || rd.Error.Code != want {
			t.Fatalf("read %s = %+v", path, rd)
		}
	}
	rd = read("/workspace/repo/text.txt", 50)
	if rd.Content != nil || rd.Encoding != nil || rd.Error == nil || rd.Error.Code != api.FsInvalidOffset {
		t.Fatalf("offset past the end = %+v", rd)
	}
	raw := a.expect(200, "POST", "/session/"+id+"/fs/read", map[string]string{"path": "/workspace/repo/missing"})
	if !strings.Contains(string(raw), `"content":null`) || !strings.Contains(string(raw), `"truncated":false`) {
		t.Fatalf("error body shape %s", raw)
	}
}

func TestFsEditTooLarge(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	edit := func(req api.FsEditRequest) api.FsEditResponse {
		t.Helper()
		req.Path = "/workspace/repo/a.txt"
		return decode[api.FsEditResponse](t, a.expect(200, "POST", "/session/"+id+"/fs/edit", req))
	}
	a.expect(200, "POST", "/session/"+id+"/fs/write", api.FsWriteRequest{Path: "/workspace/repo/a.txt", Content: []byte("one")})

	half := strings.Repeat("x", wire.MaxMsgBytes/2)
	if got := edit(api.FsEditRequest{Old: half, New: half}); got.Occurrences != nil || got.Error == nil || got.Error.Code != api.FsTooLarge {
		t.Fatalf("oversized edit = %+v", got)
	}
	if got := edit(api.FsEditRequest{Old: "one", New: "two"}); got.Error != nil {
		t.Fatalf("edit after an oversized one = %+v", got.Error)
	}
}

func TestFsListingTooLarge(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	name := strings.Repeat("<", 200)
	logical := "/workspace/repo/" + strings.Join([]string{name, name, name}, "/")
	dir := filepath.Join(a.f.container(a.cid(id)).root, strings.TrimPrefix(logical, "/workspace/"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 1200 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for op, req := range map[string]any{
		"ls":   api.FsLsRequest{Path: logical},
		"glob": api.FsGlobRequest{Pattern: "**/*", Path: "/workspace/repo"},
	} {
		got := decode[map[string]any](t, a.expect(200, "POST", "/session/"+id+"/fs/"+op, req))
		list := got["entries"]
		if op == "glob" {
			list = got["matches"]
		}
		ferr, _ := got["error"].(map[string]any)
		if entries, ok := list.([]any); !ok || len(entries) != 0 || ferr["code"] != string(api.FsTooLarge) {
			t.Errorf("oversized %s = %.300v", op, got)
		}
	}
	if got := decode[api.FsLsResponse](t, a.expect(200, "POST", "/session/"+id+"/fs/ls", api.FsLsRequest{Path: "/workspace/repo"})); got.Error != nil || len(got.Entries) != 1 {
		t.Fatalf("ls after an oversized one = %+v", got)
	}
}

func TestFsWriteDecodedOnce(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	url := "/session/" + id + "/fs/write"
	okContent := base64.StdEncoding.EncodeToString([]byte("x"))
	item := func(body string) (typ string, loc []any) {
		t.Helper()
		items, _ := detailOf(t, a.expect(422, "POST", url, body)).([]any)
		if len(items) == 0 {
			t.Fatalf("body %s: no validation items", body)
		}
		first := items[0].(map[string]any)
		loc, _ = first["loc"].([]any)
		return first["type"].(string), loc
	}
	for _, tc := range []struct {
		body, typ string
		loc       []any
	}{
		{`{"content": "` + okContent + `"}`, "missing", []any{"body", "path"}},
		{`{"path": "/workspace/repo/m.txt"}`, "missing", []any{"body", "content"}},
		{`{"path": "/workspace/repo/m.txt", "content": null}`, "missing", []any{"body", "content"}},
		{`{"path": "/workspace/repo/m.txt", "content": "!!"}`, "value_error", []any{"body", "content"}},
		{`{"path": "/workspace/repo/m.txt", "content": "` + okContent + `", "mode": "x"}`, "value_error", []any{"body", "mode"}},
		{`[]`, "json_invalid", []any{"body"}},
		{`{`, "json_invalid", []any{"body"}},
		{`{"path": "/workspace/repo/m.txt", "content": "` + okContent + `", "mode": -1}`, "greater_than_equal", []any{"body", "mode"}},
		{`{"path": "/workspace/repo/m.txt", "content": "` + okContent + `", "mode": 4096}`, "less_than_equal", []any{"body", "mode"}},
	} {
		if typ, loc := item(tc.body); typ != tc.typ || !slices.Equal(loc, tc.loc) {
			t.Errorf("body %s: type %s loc %v, want %s %v", tc.body, typ, loc, tc.typ, tc.loc)
		}
	}
	raw := a.expect(200, "POST", url, `{"path": "/workspace/repo/ok.txt", "content": "`+okContent+`", "mode": null}`)
	if strings.TrimSpace(string(raw)) != `{"error":null,"ok":true}` {
		t.Fatalf("valid write = %s", raw)
	}
}

func TestBrowserEndpointStatuses(t *testing.T) {
	cfg := withBrowser(testConfig())
	cfg.LockWait = 100 * time.Millisecond
	a := newAPI(t, cfg)
	id := a.createSession(api.StartSessionRequest{})
	unknown := sessionid.Format("node-a", randomContainerID())
	ext := newExtension(t, "a")
	good := requestJSON(t, ext.req(minBrowserMemory, 0.25))
	post := func(path, request string, archive []byte) (int, []byte) {
		return a.send("POST", path, browserStartForm(t, request, archive))
	}
	want := func(t *testing.T, gotStatus int, raw []byte, status int, detail string) {
		t.Helper()
		if gotStatus != status {
			t.Fatalf("status %d %s, want %d", gotStatus, raw, status)
		}
		if d := detailOf(t, raw); d != detail {
			t.Fatalf("detail %v, want %q", d, detail)
		}
	}

	t.Run("invalid request before unavailable", func(t *testing.T) {
		for name, request := range map[string]string{
			"bad json":     `{"memory_bytes": `,
			"not object":   `[]`,
			"low memory":   requestJSON(t, ext.req(minBrowserMemory-1, 1)),
			"low cpus":     requestJSON(t, ext.req(minBrowserMemory, 0.1)),
			"bad digest":   requestJSON(t, api.BrowserStartRequest{MemoryBytes: minBrowserMemory, Cpus: 1, ExtensionSHA256: strings.ToUpper(ext.digest)}),
			"short digest": requestJSON(t, api.BrowserStartRequest{MemoryBytes: minBrowserMemory, Cpus: 1, ExtensionSHA256: "abc"}),
			"no cpus":      `{"memory_bytes": 268435456, "extension_sha256": "` + ext.digest + `"}`,
			"too large":    `{"pad": "` + strings.Repeat("x", 64<<10) + `"}`,
		} {
			t.Run(name, func(t *testing.T) {
				status, raw := post("/session/"+id+"/browser/", request, nil)
				want(t, status, raw, 422, "request is invalid")
			})
		}
		status, raw := a.send("POST", "/session/"+id+"/browser/", multipartForm(t, part{"extension_archive", ext.archive}))
		if loc, _ := validationMsg(t, raw); status != 422 || !slices.Equal(loc, []any{"body", "request"}) {
			t.Fatalf("missing request: %d %s", status, raw)
		}
	})

	old := maxExtensionBytes
	maxExtensionBytes = 1 << 10
	t.Cleanup(func() { maxExtensionBytes = old })
	big := bytes.Repeat([]byte("x"), 2<<10)

	t.Run("unavailable before too large", func(t *testing.T) {
		status, raw := post("/session/"+id+"/browser/", good, big)
		want(t, status, raw, 503, "browser image unavailable")
	})

	a.f.set(func(f *fakeDriver) { f.images[testBrowserImage] = true })
	a.m.ProbeBrowserImage(testCtx(t))

	t.Run("too large", func(t *testing.T) {
		status, raw := post("/session/"+id+"/browser/", good, big)
		want(t, status, raw, 422, "extension archive is too large")
	})
	t.Run("unknown session", func(t *testing.T) {
		status, raw := post("/session/"+unknown+"/browser/", good, nil)
		want(t, status, raw, 404, "Session not found or already closed")
		for _, path := range []string{"/session/" + unknown + "/browser/", "/session/not-an-id/browser/?force=true"} {
			if status, raw := a.send("DELETE", path, nil); status != 200 || string(raw) != `{"saved_urls":[],"oom_killed":false}`+"\n" {
				t.Fatalf("DELETE %s = %d %s", path, status, raw)
			}
		}
	})
	t.Run("bad force", func(t *testing.T) {
		if status, raw := a.send("DELETE", "/session/"+id+"/browser/?force=maybe", nil); status != 422 {
			t.Fatalf("status %d %s", status, raw)
		}
	})
	t.Run("busy", func(t *testing.T) {
		release, err := a.h.m.locks.Acquire(testCtx(t), id, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		status, raw := post("/session/"+id+"/browser/", good, nil)
		want(t, status, raw, 409, "Session is busy")
		status, raw = a.send("DELETE", "/session/"+id+"/browser/", nil)
		want(t, status, raw, 409, "Session is busy")
	})
	t.Run("bad key", func(t *testing.T) {
		status, raw := a.send("POST", "/session/"+id+"/browser/", browserStartForm(t, good, nil), withKey("nope"))
		want(t, status, raw, 403, "Invalid API Key")
		status, raw = a.send("DELETE", "/session/"+id+"/browser/", nil, withKey("nope"))
		want(t, status, raw, 403, "Invalid API Key")
	})
}

func TestWriteJSONEscapesHTML(t *testing.T) {
	const detail = `pull "<img src=x>" & fail`
	rec := httptest.NewRecorder()
	writeDetail(rec, http.StatusBadRequest, detail)
	body := rec.Body.String()
	if strings.ContainsAny(body, "<>&") || !strings.HasSuffix(body, "\n") {
		t.Fatalf("body = %q, want <, > and & escaped and a trailing newline", body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var got api.ErrorMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Detail != detail {
		t.Fatalf("decoded = %+v, %v; want detail %q", got, err, detail)
	}
}
