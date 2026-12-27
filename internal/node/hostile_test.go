package node

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

// bodySchemas are the JSON bodies api.Routes names no schema for; "" marks a route that takes none.
var bodySchemas = map[string]string{
	"POST /session/{id}/exec/": `{"type":"object","required":["command"],"properties":{` +
		`"command":{"type":"string"},"timeout":{"type":"integer"}}}`,
	"POST /session/{id}/seed/": "",
}

// fieldSamples are the valid values of the fields whose type alone does not make one.
var fieldSamples = map[string]any{
	"base_image":       "alpine:latest",
	"path":             "/workspace/repo/a.txt",
	"pattern":          "x",
	"glob":             "*.txt",
	"content":          "eA==",
	"commands":         []any{"true"},
	"command":          "true",
	"memory_bytes":     1 << 30,
	"cpus":             1.0,
	"extension_sha256": strings.Repeat("a", 64),
	"mode":             0o644,
	"limit":            10,
	"timeout":          5,
}

var extremes = map[string][]any{
	"integer": {math.MinInt64, -1, 0, 1, math.MaxInt32 + 1, math.MaxInt64, 1e30},
	"number":  {-1, 0, 1e-300, 1e300, math.MaxInt64},
	"boolean": {true, false},
	"string": {
		"", "\x00", "..", "/../../etc/passwd", "\u017f\u212a", "((((", `[[:`, `\<`, "\n",
		strings.Repeat("a", 200<<10), strings.Repeat("a", wire.MaxMsgBytes+1),
	},
}

type schemas map[string]map[string]any

func loadSchemas(t *testing.T) schemas {
	t.Helper()
	raw, err := api.OpenAPI(obs.Version)
	if err != nil {
		t.Fatal(err)
	}
	return decode[struct {
		Components struct{ Schemas schemas }
	}](t, raw).Components.Schemas
}

func (s schemas) resolve(schema map[string]any) map[string]any {
	for {
		if ref, ok := schema["$ref"].(string); ok {
			schema = s[strings.TrimPrefix(ref, "#/components/schemas/")]
			continue
		}
		options, _ := schema["anyOf"].([]any)
		i := slices.IndexFunc(options, func(o any) bool { return o.(map[string]any)["type"] != "null" })
		if i < 0 {
			return schema
		}
		schema = options[i].(map[string]any)
	}
}

func properties(schema map[string]any) map[string]any {
	p, _ := schema["properties"].(map[string]any)
	return p
}

// sample builds a valid value with every property set.
func (s schemas) sample(name string, schema map[string]any) any {
	schema = s.resolve(schema)
	if v, ok := fieldSamples[name]; ok {
		return v
	}
	if enum, ok := schema["enum"].([]any); ok {
		return enum[0]
	}
	switch schema["type"] {
	case "object":
		out := map[string]any{}
		for p, sub := range properties(schema) {
			out[p] = s.sample(p, sub.(map[string]any))
		}
		return out
	case "array":
		return []any{s.sample("", schema["items"].(map[string]any))}
	case "integer", "number":
		return 1
	case "boolean":
		return false
	}
	return "x"
}

// variants calls fn with the whole body once per extreme value of each leaf below value.
func (s schemas) variants(name string, schema map[string]any, set func(any), at string, fn func(string)) {
	schema = s.resolve(schema)
	kind, _ := schema["type"].(string)
	try := func(v any) {
		set(v)
		label := fmt.Sprintf("%#v", v)
		if len(label) > 40 {
			label = fmt.Sprintf("%.20s… (%d bytes)", label, len(label))
		}
		fn(at + "=" + label)
	}
	switch kind {
	case "object":
		body := s.sample(name, schema).(map[string]any)
		set(body)
		for _, p := range slices.Sorted(maps.Keys(properties(schema))) {
			valid := body[p]
			s.variants(p, properties(schema)[p].(map[string]any), func(v any) { body[p] = v }, at+"."+p, fn)
			body[p] = valid
		}
	case "array":
		try([]any{})
		items := schema["items"].(map[string]any)
		s.variants("", items, func(v any) { set([]any{v}) }, at+"[]", fn)
	default:
		for _, v := range extremes[kind] {
			try(v)
		}
	}
	try(nil)
	set(s.sample(name, schema))
}

func routeSchema(t *testing.T, s schemas, r api.Route) map[string]any {
	t.Helper()
	if r.Request != "" {
		return s[r.Request]
	}
	raw, ok := bodySchemas[r.Method+" "+r.Path]
	if !ok {
		t.Fatalf("%s %s takes a body no schema describes: add it to bodySchemas", r.Method, r.Path)
	}
	if raw == "" {
		return nil
	}
	return decode[map[string]any](t, []byte(raw))
}

// Every field of every JSON body, set to values a client could send but should not, must never answer a 5xx.
func TestExtremeValuesNeverFailTheServer(t *testing.T) {
	s := loadSchemas(t)
	for _, r := range api.Routes {
		if r.Method == http.MethodGet || r.Method == http.MethodDelete {
			continue
		}
		schema := routeSchema(t, s, r)
		if schema == nil {
			continue
		}
		t.Run(r.Method+" "+r.Path, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.BrowserImage, cfg.BrowserStartTimeout = testBrowserImage, 5*time.Second
			a := newAPI(t, cfg)
			a.f.set(func(f *fakeDriver) { f.images[testBrowserImage] = true })
			a.m.ProbeBrowserImage(testCtx(t))
			id := a.createSession(api.StartSessionRequest{})
			write := api.FsWriteRequest{Path: "/workspace/repo/a.txt", Content: []byte("x\ny\n")}
			a.expect(200, "POST", "/session/"+id+"/fs/write", write)
			path := strings.ReplaceAll(r.Path, "{id}", id)
			var body any
			s.variants("", schema, func(v any) { body = v }, "body", func(label string) {
				data, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				payload := any(string(data))
				if strings.HasSuffix(r.Path, "/browser/") {
					payload = multipartForm(t, part{"request", data})
				}
				if status, raw := a.send(r.Method, path, payload); status >= 500 {
					t.Errorf("%s: %d %.200s", label, status, raw)
				}
			})
			if status, raw := a.send("GET", "/session/"+id+"/", nil); status != http.StatusNoContent {
				t.Errorf("the session no longer answers: %d %s", status, raw)
			}
		})
	}
}

// oversized makes each fs op's reply too large to send, given a workspace of long names and long lines.
// An op whose reply has a fixed size maps to nil.
var oversized = map[string]map[string]any{
	"ls":     {"path": "/workspace/repo/" + longDir},
	"glob":   {"path": "/workspace/repo", "pattern": "**/*"},
	"grep":   {"path": "/workspace/repo/lines.txt", "pattern": "<"},
	"read":   {"path": "/workspace/repo/lines.txt", "offset": 0, "limit": math.MaxInt32},
	"edit":   nil,
	"write":  nil,
	"delete": nil,
}

var longDir = strings.Repeat(strings.Repeat("<", 200)+"/", 3)

func TestOversizedRepliesStayInTheBody(t *testing.T) {
	a := newAPI(t, testConfig())
	id := a.createSession(api.StartSessionRequest{})
	files := map[string]string{"lines.txt": strings.Repeat(strings.Repeat("<", 30_000)+"\n", 3*wire.MaxMsgBytes/30_000)}
	for i := range 1200 {
		files[longDir+fmt.Sprint(i)] = "<"
	}
	a.expect(200, "POST", "/session/"+id+"/seed/", multipartForm(t, part{"repo_archive", tarOf(t, files)}))
	for _, r := range api.Routes {
		op, ok := strings.CutPrefix(r.Path, "/session/{id}/fs/")
		if !ok {
			continue
		}
		req, known := oversized[op]
		if !known {
			t.Errorf("fs/%s: add a request to oversized whose reply is over %d bytes", op, wire.MaxMsgBytes)
		}
		if req == nil {
			continue
		}
		status, raw := a.send("POST", "/session/"+id+"/fs/"+op, req)
		if status != 200 {
			t.Errorf("fs/%s with an oversized reply = %d %.200s, want 200", op, status, raw)
		}
	}
}

func TestFieldSamplesAreValid(t *testing.T) {
	s := loadSchemas(t)
	for name, req := range map[string]any{
		"FsReadRequest": &api.FsReadRequest{}, "FsEditRequest": &api.FsEditRequest{}, "FsGrepRequest": &api.FsGrepRequest{},
		"StartSessionRequest": &api.StartSessionRequest{}, "EgressConfigRequest": &api.EgressConfigRequest{},
	} {
		data, _ := json.Marshal(s.sample("", s[name]))
		if err := json.Unmarshal(data, req); err != nil {
			t.Errorf("%s: %v in %s", name, err, data)
		}
	}
	if _, err := base64.StdEncoding.DecodeString(fieldSamples["content"].(string)); err != nil {
		t.Error(err)
	}
}
