package policy

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
)

func sp(s string) *string { return &s }

func cfg(def, intercept string, rules []api.EgressRule, secrets map[string]api.EgressSecret) api.EgressConfigRequest {
	return api.EgressConfigRequest{Policy: api.EgressPolicy{Default: def, Intercept: intercept, Rules: rules}, Secrets: secrets}
}

func rule(host string, methods []string, inject, prefix *string) api.EgressRule {
	return api.EgressRule{Host: host, Methods: methods, Inject: inject, PathPrefix: prefix}
}

var scopedSecrets = map[string]api.EgressSecret{
	"main": {Header: "Authorization", Value: "M"},
	"mod":  {Header: "Authorization", Value: "S"},
}

var (
	modRule  = rule("gitlab.com", nil, sp("mod"), sp("/g/mod.git"))
	mainRule = rule("gitlab.com", nil, sp("main"), nil)
	star     = []string{"*"}
)

func mustEval(t *testing.T, c api.EgressConfigRequest) *Evaluator {
	t.Helper()
	e, err := FromConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func scoped(t *testing.T, intercept string, rules ...api.EgressRule) *Evaluator {
	return mustEval(t, cfg("deny", intercept, rules, scopedSecrets))
}

func TestEvaluate(t *testing.T) {
	gh := map[string]api.EgressSecret{"gh": {Header: "Authorization", Value: "Bearer t"}}
	ghx := map[string]api.EgressSecret{"gh": {Header: "Authorization", Value: "x"}}
	ghGet := []api.EgressRule{rule("api.github.com", []string{"GET"}, nil, nil)}
	hdr := func(v string) *Header { return &Header{"Authorization", v} }
	brHost := &BlockReason{Code: "host-not-listed"}

	dotPaths := []string{
		"/g/mod.git/../app.git/git-receive-pack",
		"/g/mod.git/./info/refs",
		"/g/mod.git/%2e%2e/app.git/x",
		"/g/mod.git/%2E%2e/app.git/x",
		"/g/mod.git/..%2fapp.git/x",
		"/g/mod.git/..%5Capp.git/x",
		"/g/mod.git/..\\app.git/x",
	}

	type tc struct {
		name           string
		ev             *Evaluator
		host, method   string
		path           *string
		allow, inter   bool
		inject         *Header
		block          *BlockReason
		checkIntercept bool
	}
	cases := []tc{
		{name: "default deny blocks unlisted", ev: mustEval(t, cfg("deny", "all", nil, nil)), host: "evil.example", method: "GET", block: brHost},
		{name: "allow lists host and injects", ev: mustEval(t, cfg("deny", "all",
			[]api.EgressRule{rule("github.com", star, sp("gh"), nil)}, gh)),
			host: "github.com", method: "POST", allow: true, inter: true, inject: hdr("Bearer t"), checkIntercept: true},
		{name: "glob subdomain GET", ev: mustEval(t, cfg("deny", "all", []api.EgressRule{rule("*.githubusercontent.com", []string{"GET"}, nil, nil)}, nil)),
			host: "raw.githubusercontent.com", method: "GET", allow: true, inter: true, checkIntercept: true},
		{name: "glob subdomain POST blocked", ev: mustEval(t, cfg("deny", "all", []api.EgressRule{rule("*.githubusercontent.com", []string{"GET"}, nil, nil)}, nil)),
			host: "raw.githubusercontent.com", method: "POST",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("*.githubusercontent.com"), Methods: []string{"GET"}}},
		{name: "credentialed cred host", ev: mustEval(t, cfg("allow", "credentialed", []api.EgressRule{rule("github.com", nil, sp("gh"), nil)}, ghx)),
			host: "github.com", method: "GET", allow: true, inter: true, inject: hdr("x"), checkIntercept: true},
		{name: "credentialed non-cred host passthrough", ev: mustEval(t, cfg("allow", "credentialed", []api.EgressRule{rule("github.com", nil, sp("gh"), nil)}, ghx)),
			host: "pypi.org", method: "GET", allow: true, inter: false, checkIntercept: true},
		{name: "connect method-restricted intercepts", ev: mustEval(t, cfg("deny", "all", ghGet, nil)),
			host: "api.github.com", method: "CONNECT", allow: true, inter: true, checkIntercept: true},
		{name: "get method-restricted allowed", ev: mustEval(t, cfg("deny", "all", ghGet, nil)),
			host: "api.github.com", method: "GET", allow: true, inter: true, checkIntercept: true},
		{name: "post method-restricted denied", ev: mustEval(t, cfg("deny", "all", ghGet, nil)),
			host: "api.github.com", method: "POST",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("api.github.com"), Methods: []string{"GET"}}},
		{name: "credentialed method-restricted forces intercept", ev: mustEval(t, cfg("deny", "credentialed", ghGet, nil)),
			host: "api.github.com", method: "CONNECT", allow: true, inter: true, checkIntercept: true},
		{name: "credentialed wildcard passthrough", ev: mustEval(t, cfg("deny", "credentialed", []api.EgressRule{rule("pypi.org", star, nil, nil)}, nil)),
			host: "pypi.org", method: "CONNECT", allow: true, inter: false, checkIntercept: true},
		{name: "connect unlisted denied", ev: mustEval(t, cfg("deny", "all", ghGet, nil)),
			host: "evil.example", method: "CONNECT", block: brHost},
		{name: "default allow method limit on listed host", ev: mustEval(t, cfg("allow", "all", ghGet, nil)),
			host: "api.github.com", method: "POST",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("api.github.com"), Methods: []string{"GET"}}},
		{name: "default allow connect listed", ev: mustEval(t, cfg("allow", "all", ghGet, nil)),
			host: "api.github.com", method: "CONNECT", allow: true, inter: true, checkIntercept: true},
		{name: "default allow unlisted", ev: mustEval(t, cfg("allow", "all", ghGet, nil)),
			host: "unlisted.example", method: "POST", allow: true, inter: true, checkIntercept: true},
		{name: "upper host GET", ev: mustEval(t, cfg("allow", "all", ghGet, nil)),
			host: "API.GITHUB.COM", method: "GET", allow: true, inter: true, checkIntercept: true},
		{name: "upper host POST denied", ev: mustEval(t, cfg("allow", "all", ghGet, nil)),
			host: "API.GITHUB.COM", method: "POST",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("api.github.com"), Methods: []string{"GET"}}},
		{name: "mixed host POST denied", ev: mustEval(t, cfg("allow", "all", ghGet, nil)),
			host: "Api.GitHub.Com", method: "POST",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("api.github.com"), Methods: []string{"GET"}}},
		{name: "rule case normalised", ev: mustEval(t, cfg("deny", "all", []api.EgressRule{rule("API.GitHub.Com", []string{"GET"}, nil, nil)}, nil)),
			host: "api.github.com", method: "GET", allow: true, inter: true, checkIntercept: true},
		{name: "glob case insensitive", ev: mustEval(t, cfg("deny", "all", []api.EgressRule{rule("*.githubusercontent.com", []string{"GET"}, nil, nil)}, nil)),
			host: "RAW.GithubUserContent.com", method: "GET", allow: true, inter: true, checkIntercept: true},
		{name: "lowercase method normalised", ev: mustEval(t, cfg("deny", "all", ghGet, nil)),
			host: "api.github.com", method: "get", allow: true, inter: true, checkIntercept: true},
		{name: "unknown default fails closed", ev: mustEval(t, cfg("allowed", "all", nil, nil)),
			host: "unlisted.example", method: "GET", block: brHost},
		{name: "unknown intercept fails closed to all", ev: mustEval(t, cfg("allow", "credentialled", nil, nil)),
			host: "pypi.org", method: "GET", allow: true, inter: true, checkIntercept: true},
		{name: "multiple matching rules cite first", ev: mustEval(t, cfg("deny", "all", []api.EgressRule{
			rule("*.github.com", []string{"GET"}, nil, nil), rule("api.github.com", []string{"POST"}, nil, nil)}, nil)),
			host: "api.github.com", method: "DELETE",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("*.github.com"), Methods: []string{"GET"}}},
		{name: "multi-method echo", ev: mustEval(t, cfg("deny", "all", []api.EgressRule{rule("api.github.com", []string{"get", "POST"}, nil, nil)}, nil)),
			host: "api.github.com", method: "DELETE",
			block: &BlockReason{Code: "method-not-allowed", Host: sp("api.github.com"), Methods: []string{"GET", "POST"}}},
		{name: "path scoped wins for its repo", ev: scoped(t, "all", modRule, mainRule),
			host: "gitlab.com", method: "GET", path: sp("/g/mod.git/info/refs"), allow: true, inter: true, inject: hdr("S"), checkIntercept: true},
		{name: "path scoped falls through to host-wide", ev: scoped(t, "all", modRule, mainRule),
			host: "gitlab.com", method: "POST", path: sp("/g/app.git/git-receive-pack"), allow: true, inter: true, inject: hdr("M"), checkIntercept: true},
		{name: "whole segments only", ev: scoped(t, "all", rule("gitlab.com", nil, sp("mod"), sp("/g/app.git")), mainRule),
			host: "gitlab.com", method: "GET", path: sp("/g/app.git-old/info/refs"), allow: true, inter: true, inject: hdr("M"), checkIntercept: true},
		{name: "exact prefix path", ev: scoped(t, "all", rule("gitlab.com", nil, sp("mod"), sp("/g/app.git")), mainRule),
			host: "gitlab.com", method: "GET", path: sp("/g/app.git"), allow: true, inter: true, inject: hdr("S"), checkIntercept: true},
		{name: "query ignored", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "GET", path: sp("/g/mod.git/info/refs?service=git-upload-pack"), allow: true, inter: true, checkIntercept: true, inject: hdr("S")},
		{name: "query with slash ignored", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "GET", path: sp("/g/mod.git?x=/y"), allow: true, inter: true, checkIntercept: true, inject: hdr("S")},
		{name: "query cannot smuggle prefix", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "GET", path: sp("/g/other.git?x=/g/mod.git"),
			block: &BlockReason{Code: "path-not-listed", Path: sp("/g/other.git")}},
		{name: "connect reaches path-scoped host", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "CONNECT", allow: true, inter: true, checkIntercept: true, inject: hdr("S")},
		{name: "connect intercepts path-scoped before injecting under credentialed",
			ev:   scoped(t, "credentialed", rule("gitlab.com", nil, nil, sp("/g/mod.git")), mainRule),
			host: "gitlab.com", method: "CONNECT", allow: true, inter: true, checkIntercept: true},
		{name: "connect credentialed passthrough", ev: scoped(t, "credentialed", rule("gitlab.com", nil, nil, nil)),
			host: "gitlab.com", method: "CONNECT", allow: true, inter: false, checkIntercept: true},
		{name: "connect intercepts when later rule injects", ev: scoped(t, "credentialed", rule("gitlab.com", nil, nil, nil), mainRule),
			host: "gitlab.com", method: "CONNECT", allow: true, inter: true, checkIntercept: true},
		{name: "connect with path matched on path", ev: scoped(t, "all", modRule, mainRule),
			host: "gitlab.com", method: "CONNECT", path: sp("/g/app.git/info/refs"), allow: true, inter: true, inject: hdr("M"), checkIntercept: true},
		{name: "unmatched path path-not-listed", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "GET", path: sp("/g/other.git/info/refs?x=1"),
			block: &BlockReason{Code: "path-not-listed", Path: sp("/g/other.git/info/refs")}},
		{name: "missing path does not match path-scoped rule", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "GET", block: &BlockReason{Code: "path-not-listed"}},
		{name: "path-prefix with explicit wildcard", ev: scoped(t, "all", rule("gitlab.com", star, nil, sp("/g/mod.git"))),
			host: "gitlab.com", method: "POST", path: sp("/g/mod.git/x"), allow: true, inter: true, checkIntercept: true},
		{name: "dotted names are not dot segments", ev: scoped(t, "all", modRule),
			host: "gitlab.com", method: "GET", path: sp("/g/mod.git/.hidden/..a/b.."), allow: true, inter: true, checkIntercept: true, inject: hdr("S")},
	}
	for _, p := range dotPaths {
		cases = append(cases,
			tc{name: "dot segment inherits no secret " + p, ev: scoped(t, "all", modRule, mainRule),
				host: "gitlab.com", method: "POST", path: sp(p), allow: true, inter: true, inject: hdr("M"), checkIntercept: true},
			tc{name: "dot segment denied on path-only host " + p, ev: scoped(t, "all", modRule),
				host: "gitlab.com", method: "GET", path: sp(p), block: &BlockReason{Code: "path-not-listed", Path: sp(strings.SplitN(p, "?", 2)[0])}},
		)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := c.ev.Evaluate(c.host, c.method, c.path)
			if d.Allow != c.allow {
				t.Fatalf("allow = %v, want %v (%+v)", d.Allow, c.allow, d)
			}
			if c.checkIntercept && d.Intercept != c.inter {
				t.Fatalf("intercept = %v, want %v", d.Intercept, c.inter)
			}
			if !reflect.DeepEqual(d.Inject, c.inject) {
				t.Fatalf("inject = %+v, want %+v", d.Inject, c.inject)
			}
			if !reflect.DeepEqual(d.Block, c.block) {
				t.Fatalf("block = %+v, want %+v", d.Block, c.block)
			}
		})
	}
}

func TestNamed(t *testing.T) {
	const host = "git.internal.example"
	exact, wildcard := rule(host, nil, nil, nil), rule("*.internal.example", nil, nil, nil)
	for _, c := range []struct {
		name  string
		ev    *Evaluator
		path  *string
		named bool
	}{
		{"exact rule", scoped(t, "all", exact), nil, true},
		{"exact rule in another case", scoped(t, "all", rule("GIT.Internal.Example", nil, nil, nil)), nil, true},
		{"star", scoped(t, "all", wildcard), nil, false},
		{"question mark", scoped(t, "all", rule("gi?.internal.example", nil, nil, nil)), nil, false},
		{"class", scoped(t, "all", rule("[g]it.internal.example", nil, nil, nil)), nil, false},
		{"first match wins, wildcard", scoped(t, "all", wildcard, exact), nil, false},
		{"first match wins, exact", scoped(t, "all", exact, wildcard), nil, true},
		{"default allow", mustEval(t, cfg("allow", "all", []api.EgressRule{rule("other.example", nil, nil, nil)}, nil)), nil, false},
		{"default allow, path rule covers", mustEval(t, cfg("allow", "all", []api.EgressRule{rule(host, nil, nil, sp("/a"))}, nil)), sp("/a/x"), true},
		{"default allow, path rule does not cover", mustEval(t, cfg("allow", "all", []api.EgressRule{rule(host, nil, nil, sp("/a"))}, nil)), sp("/b"), false},
	} {
		if d := c.ev.Evaluate(host, "GET", c.path); !d.Allow || d.Named != c.named {
			t.Errorf("%s: allow %v named %v, want an allowed request with named %v", c.name, d.Allow, d.Named, c.named)
		}
	}
}

func TestDenyAll(t *testing.T) {
	d := DenyAll.Evaluate("example.com", "GET", nil)
	if d.Allow || d.Block == nil || d.Block.Code != "host-not-listed" {
		t.Fatalf("DenyAll = %+v", d)
	}
}

func TestFromConfigFailsClosed(t *testing.T) {
	errCases := []struct {
		name, want string
		c          api.EgressConfigRequest
	}{
		{"empty methods", "methods", cfg("deny", "all", []api.EgressRule{rule("api.github.com", []string{}, nil, nil)}, nil)},
		{"unknown secret", "unknown secret", cfg("deny", "all", []api.EgressRule{rule("github.com", star, sp("ghx"), nil)}, nil)},
		{"path_prefix with GET", "path_prefix", cfg("deny", "all", []api.EgressRule{rule("gitlab.com", []string{"GET"}, nil, sp("/g/mod.git"))}, nil)},
		{"path_prefix with GET,POST", "path_prefix", cfg("deny", "all", []api.EgressRule{rule("gitlab.com", []string{"GET", "POST"}, nil, sp("/g/mod.git"))}, nil)},
		{"path_prefix with POST", "path_prefix", cfg("deny", "all", []api.EgressRule{rule("gitlab.com", []string{"POST"}, nil, sp("/g/mod.git"))}, nil)},
		{"invalid path_prefix", "invalid path_prefix", cfg("deny", "all", []api.EgressRule{rule("gitlab.com", nil, nil, sp("/g/../mod.git"))}, nil)},
	}
	for _, c := range errCases {
		t.Run(c.name, func(t *testing.T) {
			e, err := FromConfig(c.c)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want containing %q", err, c.want)
			}
			if e != nil {
				t.Fatal("evaluator must be nil on error")
			}
		})
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		pat, s string
		want   bool
	}{
		{"*", "a.b/c", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{"[ab]x", "bx", true},
		{"[!ab]x", "bx", false},
		{"[!ab]x", "cx", true},
		{"[a-c]x", "bx", true},
		{"[]x]", "]", true},
		{"[x", "[x", true},
		{"a*b*c", "aXbYbZc", true},
		{"a*b*c", "aXbYbZ", false},
		{"*a*b", "aab", true},
		{"a*a", "a", false},
		{"*?", "", false},
		{"**", "", true},
		{"*[ab]", "xxb", true},
		{"*.example.com", ".example.com", true},
		{"*x*", "abc", false},
		{"a*", "a", true},
	} {
		if got := globMatch(c.pat, c.s); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", c.pat, c.s, got, c.want)
		}
	}
}

func TestGlobPathologicalIsFast(t *testing.T) {
	pattern := strings.Repeat("*a", 12) + "*b"
	host := strings.Repeat("a", 300)
	done := make(chan bool, 1)
	start := time.Now()
	go func() { done <- globMatch(pattern, host) }()
	select {
	case got := <-done:
		if got {
			t.Fatal("pathological pattern must not match")
		}
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("globMatch took %v, want < 100ms", d)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("globMatch did not finish within 100ms")
	}
}
