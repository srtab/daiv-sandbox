package policy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const (
	ReasonHostNotListed      = "host-not-listed"
	ReasonMethodNotAllowed   = "method-not-allowed"
	ReasonHostHeaderMismatch = "host-header-mismatch"
	ReasonPathNotListed      = "path-not-listed"
)

type Header struct{ Name, Value string }

type BlockReason struct {
	Code    string
	Host    *string
	Methods []string
	Path    *string
}

type Decision struct {
	Allow, Intercept bool
	Named            bool // the allowing rule's host has no glob
	Inject           *Header
	Block            *BlockReason
}

type compiledRule struct {
	host       string
	methods    []string
	inject     *string
	pathPrefix *string
}

func (r *compiledRule) namesHost() bool { return !strings.ContainsAny(r.host, "*?[") }

func (r *compiledRule) needsInterception() bool {
	return r.inject != nil || !slices.Contains(r.methods, "*") || r.pathPrefix != nil
}

func (r *compiledRule) matchesPath(path *string, method string) bool {
	if r.pathPrefix == nil {
		return true
	}
	if path == nil {
		return method == "CONNECT"
	}
	p := *r.pathPrefix
	return (*path == p || strings.HasPrefix(*path, p+"/")) && !api.HasDotSegment(*path)
}

type Evaluator struct {
	def       string
	intercept string
	rules     []compiledRule
	secrets   map[string]Header
}

var DenyAll = &Evaluator{def: "deny", intercept: "all"}

func FromConfig(cfg api.EgressConfigRequest) (*Evaluator, error) {
	secrets := make(map[string]Header, len(cfg.Secrets))
	for name, s := range cfg.Secrets {
		secrets[name] = Header{s.Header, s.Value}
	}
	rules := make([]compiledRule, 0, len(cfg.Policy.Rules))
	for _, r := range cfg.Policy.Rules {
		methods := []string{"*"}
		if r.Methods != nil {
			methods = make([]string, len(r.Methods))
			for i, m := range r.Methods {
				methods[i] = strings.ToUpper(m)
			}
		}
		if len(methods) == 0 {
			return nil, fmt.Errorf("egress: rule for host %q has empty methods; use ['*'] for any", r.Host)
		}
		if r.Inject != nil {
			if _, ok := secrets[*r.Inject]; !ok {
				return nil, fmt.Errorf("egress: rule for host %q references unknown secret %q", r.Host, *r.Inject)
			}
		}
		if r.PathPrefix != nil {
			if !api.ValidPathPrefix(*r.PathPrefix) {
				return nil, fmt.Errorf("egress: rule for host %q has invalid path_prefix %q", r.Host, *r.PathPrefix)
			}
			if !slices.Equal(methods, []string{"*"}) {
				return nil, fmt.Errorf("egress: rule for host %q combines path_prefix with a methods restriction", r.Host)
			}
		}
		rules = append(rules, compiledRule{host: strings.ToLower(r.Host), methods: methods, inject: r.Inject, pathPrefix: r.PathPrefix})
	}
	def := cfg.Policy.Default
	if def != "deny" && def != "allow" {
		def = "deny"
	}
	intercept := cfg.Policy.Intercept
	if intercept != "all" && intercept != "credentialed" {
		intercept = "all"
	}
	return &Evaluator{def: def, intercept: intercept, rules: rules, secrets: secrets}, nil
}

func (e *Evaluator) Evaluate(host, method string, path *string) Decision {
	host = strings.ToLower(host)
	method = strings.ToUpper(method)
	if path != nil {
		p, _, _ := strings.Cut(*path, "?")
		path = &p
	}
	var hostRules, pathRules []*compiledRule
	for i := range e.rules {
		if globMatch(e.rules[i].host, host) {
			hostRules = append(hostRules, &e.rules[i])
		}
	}
	for _, r := range hostRules {
		if r.matchesPath(path, method) {
			pathRules = append(pathRules, r)
		}
	}
	for _, r := range pathRules {
		if method != "CONNECT" && !slices.Contains(r.methods, "*") && !slices.Contains(r.methods, method) {
			continue
		}
		var inject *Header
		if r.inject != nil {
			if h, ok := e.secrets[*r.inject]; ok {
				inject = &h
			}
		}
		intercept := e.intercept == "all" || slices.ContainsFunc(hostRules, (*compiledRule).needsInterception)
		return Decision{Allow: true, Intercept: intercept, Named: r.namesHost(), Inject: inject}
	}
	if method != "CONNECT" && len(pathRules) > 0 {
		h := pathRules[0].host
		return Decision{Block: &BlockReason{Code: ReasonMethodNotAllowed, Host: &h, Methods: slices.Clone(pathRules[0].methods)}}
	}
	if e.def == "allow" {
		return Decision{Allow: true, Intercept: e.intercept == "all"}
	}
	if len(hostRules) > 0 {
		return Decision{Block: &BlockReason{Code: ReasonPathNotListed, Path: path}}
	}
	return Decision{Block: &BlockReason{Code: ReasonHostNotListed}}
}

// globMatch backtracks only to the most recent '*': every other token consumes exactly one rune,
// so an earlier star never needs a different split and matching stays polynomial, not exponential.
func globMatch(pattern, s string) bool {
	p, r := []rune(pattern), []rune(s)
	pi, si, star, resume := 0, 0, -1, 0
	for si < len(r) {
		if pi < len(p) && p[pi] == '*' {
			star, resume = pi, si
			pi++
			continue
		}
		if pi < len(p) {
			if width, ok := matchToken(p[pi:], r[si]); ok {
				pi += width
				si++
				continue
			}
		}
		if star < 0 {
			return false
		}
		resume++
		pi, si = star+1, resume
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func matchToken(p []rune, c rune) (width int, ok bool) {
	switch p[0] {
	case '?':
		return 1, true
	case '[':
		if end := classEnd(p); end >= 0 {
			return end + 1, classMatch(p[1:end], c)
		}
	}
	return 1, p[0] == c
}

func classEnd(p []rune) int {
	j := 1
	if j < len(p) && p[j] == '!' {
		j++
	}
	if j < len(p) && p[j] == ']' {
		j++
	}
	for j < len(p) && p[j] != ']' {
		j++
	}
	if j >= len(p) {
		return -1
	}
	return j
}

func classMatch(set []rune, c rune) bool {
	negate := len(set) > 0 && set[0] == '!'
	if negate {
		set = set[1:]
	}
	matched := false
	for i := 0; i < len(set); i++ {
		if i+2 < len(set) && set[i+1] == '-' {
			if set[i] <= c && c <= set[i+2] {
				matched = true
			}
			i += 2
		} else if set[i] == c {
			matched = true
		}
	}
	return matched != negate
}
