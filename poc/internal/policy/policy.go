package policy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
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
	Inject           *Header
	Block            *BlockReason
}

type compiledRule struct {
	host       string
	methods    []string
	inject     *string
	pathPrefix *string
}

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
		return Decision{Allow: true, Intercept: intercept, Inject: inject}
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

func globMatch(pattern, s string) bool {
	return globRunes([]rune(pattern), []rune(s))
}

func globRunes(p, s []rune) bool {
	for len(p) > 0 {
		switch p[0] {
		case '*':
			for len(p) > 0 && p[0] == '*' {
				p = p[1:]
			}
			if len(p) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if globRunes(p, s[i:]) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
			p, s = p[1:], s[1:]
		case '[':
			end := classEnd(p)
			if end < 0 {
				if len(s) == 0 || s[0] != '[' {
					return false
				}
				p, s = p[1:], s[1:]
				continue
			}
			if len(s) == 0 || !classMatch(p[1:end], s[0]) {
				return false
			}
			p, s = p[end+1:], s[1:]
		default:
			if len(s) == 0 || s[0] != p[0] {
				return false
			}
			p, s = p[1:], s[1:]
		}
	}
	return len(s) == 0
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
