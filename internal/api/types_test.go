package api

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var fixtureTypes = map[string]func() any{
	"StartSessionRequest":  func() any { return new(StartSessionRequest) },
	"StartSessionResponse": func() any { return new(StartSessionResponse) },
	"SeedSessionResponse":  func() any { return new(SeedSessionResponse) },
	"RunRequest":           func() any { return new(RunRequest) },
	"RunResponse":          func() any { return new(RunResponse) },
	"ErrorMessage":         func() any { return new(ErrorMessage) },
	"FsError":              func() any { return new(FsError) },
	"FsLsRequest":          func() any { return new(FsLsRequest) },
	"FsLsResponse":         func() any { return new(FsLsResponse) },
	"FsReadRequest":        func() any { return new(FsReadRequest) },
	"FsReadResponse":       func() any { return new(FsReadResponse) },
	"FsGrepRequest":        func() any { return new(FsGrepRequest) },
	"FsGrepResponse":       func() any { return new(FsGrepResponse) },
	"FsGlobRequest":        func() any { return new(FsGlobRequest) },
	"FsGlobResponse":       func() any { return new(FsGlobResponse) },
	"FsWriteRequest":       func() any { return new(FsWriteRequest) },
	"FsWriteResponse":      func() any { return new(FsWriteResponse) },
	"FsEditRequest":        func() any { return new(FsEditRequest) },
	"FsEditResponse":       func() any { return new(FsEditResponse) },
	"FsDeleteRequest":      func() any { return new(FsDeleteRequest) },
	"FsDeleteResponse":     func() any { return new(FsDeleteResponse) },
	"SandboxCapabilities":  func() any { return new(Capabilities) },
	"EgressConfigRequest":  func() any { return new(EgressConfigRequest) },
}

func TestFixturesRoundTrip(t *testing.T) {
	files, err := filepath.Glob("testdata/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures found: %v", err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		model, _, _ := strings.Cut(name, "_")
		t.Run(name, func(t *testing.T) {
			newType, ok := fixtureTypes[model]
			if !ok {
				t.Fatalf("no Go type registered for %s", model)
			}
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			v := newType()
			if err := json.Unmarshal(raw, v); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			out, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var want, got any
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("round trip differs\nwant %s\ngot  %s", raw, out)
			}
		})
	}
}

func TestFsErrorCodeValues(t *testing.T) {
	want := map[FsErrorCode]string{
		FsInvalidPath: "invalid_path", FsNotFound: "not_found", FsNotADirectory: "not_a_directory",
		FsIsADirectory: "is_a_directory", FsNotATextFile: "not_a_text_file", FsStringNotFound: "string_not_found",
		FsMultipleOccurrences: "multiple_occurrences", FsAlreadyExists: "already_exists", FsTooLarge: "too_large",
		FsInvalidOffset: "invalid_offset", FsPermissionDenied: "permission_denied", FsExecFailed: "exec_failed",
		FsInvalidPattern: "invalid_pattern",
	}
	for code, s := range want {
		if string(code) != s {
			t.Errorf("%q != %q", code, s)
		}
	}
	if len(want) != 13 {
		t.Fatalf("expected 13 codes, got %d", len(want))
	}
}

func rule(host string) EgressRule { return EgressRule{Host: host} }

func config(rules ...EgressRule) *EgressConfigRequest {
	return &EgressConfigRequest{Policy: EgressPolicy{Rules: rules}}
}

func TestEgressValidate(t *testing.T) {
	prefix := func(p string, methods ...string) EgressRule {
		return EgressRule{Host: "h.com", PathPrefix: &p, Methods: methods}
	}
	secrets := map[string]EgressSecret{"gh": {Header: "Authorization", Value: "v"}}

	tests := []struct {
		name string
		cfg  *EgressConfigRequest
		err  error
		any  bool
	}{
		{name: "deny default without rules", cfg: config(), err: ErrPermitsNothing},
		{name: "allow default without rules", cfg: &EgressConfigRequest{Policy: EgressPolicy{Default: "allow"}}},
		{name: "empty host", cfg: config(rule("")), any: true},
		{name: "host with space", cfg: config(rule("a b.com")), any: true},
		{name: "host with control char", cfg: config(rule("a\x01b")), any: true},
		{name: "empty methods", cfg: config(EgressRule{Host: "h.com", Methods: []string{}}), any: true},
		{name: "path prefix trailing slash", cfg: config(prefix("/a/")), any: true},
		{name: "path prefix dot segment", cfg: config(prefix("/a/../b")), any: true},
		{name: "path prefix encoded dot segment", cfg: config(prefix("/a/%2e%2e/b")), any: true},
		{name: "path prefix backslash dot segment", cfg: config(prefix(`/a\..\b`)), any: true},
		{name: "path prefix with query", cfg: config(prefix("/a?x")), any: true},
		{name: "path prefix relative", cfg: config(prefix("a")), any: true},
		{name: "path prefix with GET", cfg: config(prefix("/a", "GET")), any: true},
		{name: "bad intercept", cfg: &EgressConfigRequest{Policy: EgressPolicy{Intercept: "some", Rules: []EgressRule{rule("h.com")}}}, any: true},
		{name: "bad default", cfg: &EgressConfigRequest{Policy: EgressPolicy{Default: "maybe", Rules: []EgressRule{rule("h.com")}}}, any: true},
		{name: "header with space", cfg: &EgressConfigRequest{
			Policy:  EgressPolicy{Rules: []EgressRule{rule("h.com")}},
			Secrets: map[string]EgressSecret{"s": {Header: "Bad Header", Value: "v"}},
		}, any: true},
		{name: "empty header", cfg: &EgressConfigRequest{
			Policy:  EgressPolicy{Rules: []EgressRule{rule("h.com")}},
			Secrets: map[string]EgressSecret{"s": {Header: "", Value: "v"}},
		}, any: true},
		{name: "value with CRLF", cfg: &EgressConfigRequest{
			Policy:  EgressPolicy{Rules: []EgressRule{rule("h.com")}},
			Secrets: map[string]EgressSecret{"s": {Header: "X", Value: "a\r\nb"}},
		}, any: true},
		{name: "value with NUL", cfg: &EgressConfigRequest{
			Policy:  EgressPolicy{Rules: []EgressRule{rule("h.com")}},
			Secrets: map[string]EgressSecret{"s": {Header: "X", Value: "a\x00b"}},
		}, any: true},
		{name: "inject unknown secret", cfg: &EgressConfigRequest{
			Policy:  EgressPolicy{Rules: []EgressRule{{Host: "h.com", Inject: ptr("nope")}}},
			Secrets: secrets,
		}, any: true},
		{name: "valid", cfg: &EgressConfigRequest{
			Policy:  EgressPolicy{Rules: []EgressRule{{Host: "h.com", Inject: ptr("gh")}, prefix("/a/b")}},
			Secrets: secrets,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			switch {
			case tc.err != nil && !errors.Is(err, tc.err):
				t.Fatalf("got %v, want %v", err, tc.err)
			case tc.any && err == nil:
				t.Fatal("expected an error")
			case tc.err == nil && !tc.any && err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestEgressValidateNormalises(t *testing.T) {
	cfg := config(EgressRule{Host: "h.com", Methods: []string{"get", "Post"}}, rule("g.com"))
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Policy.Rules[0].Methods; !reflect.DeepEqual(got, []string{"GET", "POST"}) {
		t.Fatalf("methods = %v", got)
	}
	if got := cfg.Policy.Rules[1].Methods; !reflect.DeepEqual(got, []string{"*"}) {
		t.Fatalf("default methods = %v", got)
	}
	if cfg.Policy.Default != "deny" || cfg.Policy.Intercept != "all" {
		t.Fatalf("defaults = %q %q", cfg.Policy.Default, cfg.Policy.Intercept)
	}
}

func TestValidPathPrefix(t *testing.T) {
	for p, want := range map[string]bool{
		"/a": true, "/a/b.git": true, "/": false, "": false, "a": false, "/a/": false, "/a b": false,
		"/a#b": false, "/a/./b": false, "/a/%2E%2e/b": false, "/a/\x7f": false, "/%zz/..": false,
	} {
		if got := ValidPathPrefix(p); got != want {
			t.Errorf("ValidPathPrefix(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestWriteDeleteResponseOK(t *testing.T) {
	out, _ := json.Marshal(FsWriteResponse{})
	if string(out) != `{"error":null,"ok":true}` {
		t.Fatalf("got %s", out)
	}
	out, _ = json.Marshal(FsDeleteResponse{Error: &FsError{Code: FsNotFound, Message: "x"}})
	if !strings.Contains(string(out), `"ok":false`) {
		t.Fatalf("got %s", out)
	}
}

func ptr[T any](v T) *T { return &v }
