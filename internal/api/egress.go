package api

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

var ErrPermitsNothing = errors.New(
	"egress policy permits nothing: a deny-default policy needs at least one rule " +
		"(omit `egress` for a network-isolated sandbox, or set policy.default='allow')")

type EgressRule struct {
	Host       string   `json:"host"`
	Methods    []string `json:"methods"`
	Inject     *string  `json:"inject"`
	PathPrefix *string  `json:"path_prefix"`
}

type EgressSecret struct {
	Header string `json:"header"`
	Value  string `json:"value"`
}

type EgressPolicy struct {
	Default   string       `json:"default"`
	Intercept string       `json:"intercept"`
	Rules     []EgressRule `json:"rules"`
}

type EgressConfigRequest struct {
	Policy  EgressPolicy            `json:"policy"`
	Secrets map[string]EgressSecret `json:"secrets"`
}

func isHeaderTokenChar(c rune) bool {
	return c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		strings.ContainsRune("!#$%&'*+.^_`|~-", c))
}

func (r *EgressRule) validate() error {
	if r.Host == "" || strings.IndexFunc(r.Host, func(c rune) bool { return unicode.IsSpace(c) || c < 0x20 }) >= 0 {
		return errors.New("host must be a non-empty glob without whitespace or control characters")
	}
	if r.Methods == nil {
		r.Methods = []string{"*"}
	}
	if len(r.Methods) == 0 {
		return errors.New("methods must not be empty; use ['*'] to allow all methods")
	}
	for i, m := range r.Methods {
		r.Methods[i] = strings.ToUpper(m)
	}
	if r.PathPrefix != nil {
		if !ValidPathPrefix(*r.PathPrefix) {
			return errors.New("path_prefix must start with '/', not end with '/', and contain no whitespace, " +
				"control characters, '?', '#' or '.'/'..' segments")
		}
		if len(r.Methods) != 1 || r.Methods[0] != "*" {
			return errors.New("path_prefix cannot be combined with a methods restriction; it only scopes grants")
		}
	}
	return nil
}

func (s EgressSecret) validate() error {
	if s.Header == "" || strings.IndexFunc(s.Header, func(c rune) bool { return !isHeaderTokenChar(c) }) >= 0 {
		return fmt.Errorf("%q is not a valid HTTP header name (RFC 7230 token)", s.Header)
	}
	if strings.ContainsAny(s.Value, "\r\n\x00") {
		return errors.New("header value must not contain control characters (CR, LF, NUL)")
	}
	return nil
}

func (c *EgressConfigRequest) Validate() error {
	p := &c.Policy
	switch p.Default {
	case "":
		p.Default = "deny"
	case "deny", "allow":
	default:
		return fmt.Errorf("policy.default must be 'deny' or 'allow', got %q", p.Default)
	}
	switch p.Intercept {
	case "":
		p.Intercept = "all"
	case "all", "credentialed":
	default:
		return fmt.Errorf("policy.intercept must be 'all' or 'credentialed', got %q", p.Intercept)
	}
	for name, s := range c.Secrets {
		if err := s.validate(); err != nil {
			return fmt.Errorf("secret %q: %w", name, err)
		}
	}
	for i := range p.Rules {
		if err := p.Rules[i].validate(); err != nil {
			return fmt.Errorf("rule %d: %w", i, err)
		}
	}
	if p.Default == "deny" && len(p.Rules) == 0 {
		return ErrPermitsNothing
	}
	for _, r := range p.Rules {
		if r.Inject != nil {
			if _, ok := c.Secrets[*r.Inject]; !ok {
				return fmt.Errorf("rule for host %q references unknown secret %q", r.Host, *r.Inject)
			}
		}
	}
	return nil
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func unquote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && hexVal(s[i+1]) >= 0 && hexVal(s[i+2]) >= 0 {
			b.WriteByte(byte((hexVal(s[i+1])<<4 | hexVal(s[i+2])) & 0xff))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func HasDotSegment(path string) bool {
	for seg := range strings.FieldsFuncSeq(unquote(path), func(c rune) bool { return c == '/' || c == '\\' }) {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func ValidPathPrefix(prefix string) bool {
	return strings.HasPrefix(prefix, "/") && !strings.HasSuffix(prefix, "/") &&
		strings.IndexFunc(prefix, func(c rune) bool { return unicode.IsSpace(c) || !unicode.IsPrint(c) || c == '?' || c == '#' }) < 0 &&
		!HasDotSegment(prefix)
}
