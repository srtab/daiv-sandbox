//go:build ruleguard

// Package gorules holds the project's own lint rules; golangci-lint runs them through gocritic's ruleguard.
// An exception is a "//nolint:gocritic // reason" on the line.
package gorules

import "github.com/quasilyte/go-ruleguard/dsl"

func walkDir(m dsl.Matcher) {
	m.Match(`filepath.WalkDir($*_)`, `filepath.Walk($*_)`, `fs.WalkDir($*_)`).
		Where(!m.File().Name.Matches(`_test\.go$`)).
		Report(`use Workspace.walk: it follows a symlinked root and reports the paths it cannot read`)
}

func durationOverflow(m dsl.Matcher) {
	m.Match(`time.Duration($n) * $unit`, `$unit * time.Duration($n)`).
		Where(!m["n"].Const && m["unit"].Const && !m.File().Name.Matches(`_test\.go$`)).
		Report(`this overflows for a large $n: use wire.Seconds, which saturates`)
}

func sumOverflow(m dsl.Matcher) {
	m.Match(`min($a + $b, $*_)`, `min($_, $a + $b)`).
		Where(!m["a"].Const && !m["b"].Const && !m["a"].Text.Matches(`^(len|cap)\(`)).
		Report(`$a + $b can overflow before min bounds it: compare $b with what is left instead`)
}

func sizedBuffer(m dsl.Matcher) {
	m.Match(`make([]byte, $n)`, `make([]byte, $_, $n)`).
		Where(!m["n"].Const && !m["n"].Type.Is(`byte`) && !m.File().Name.Matches(`_test\.go$`)).
		Report(`bound $n before allocating it, or let io.ReadAll(io.LimitReader(...)) grow the buffer`)
}

func linkConfig(m dsl.Matcher) {
	m.Match(`yamux.DefaultConfig()`, `yamux.Client($*_)`, `yamux.Server($*_)`).
		Where(!m.File().PkgPath.Matches(`/internal/wire$`) && !m.File().Name.Matches(`_test\.go$`)).
		Report(`make links with the wire package: yamux's defaults time out on the sandbox's warped clock`)
}

func streamConn(m dsl.Matcher) {
	m.Match(`type $_ struct { *yamux.Stream }`, `struct { *yamux.Stream }`).
		Where(!m.File().PkgPath.Matches(`/internal/wire$`)).
		Report(`use wire.StreamConn: closing a bare yamux stream leaves a blocked Read waiting`)
}

func sandboxClock(m dsl.Matcher) {
	m.Match(`time.AfterFunc($*_)`, `time.NewTimer($*_)`, `time.NewTicker($*_)`, `time.After($*_)`, `time.Tick($*_)`,
		`time.Sleep($*_)`, `time.Since($*_)`, `time.Until($*_)`, `time.Now().Add($*_)`,
		`context.WithTimeout($*_)`, `context.WithDeadline($*_)`).
		Where(m.File().PkgPath.Matches(`/internal/agent$`) && !m.File().Name.Matches(`_test\.go$`)).
		Report(`the sandbox's clock is warped under gVisor: let the node time this`)
}

func sentryHub(m dsl.Matcher) {
	m.Match(`sentry.CaptureEvent($*_)`, `sentry.CaptureException($*_)`, `sentry.CaptureMessage($*_)`,
		`sentry.WithScope($*_)`, `sentry.ConfigureScope($*_)`).
		Where(!m.File().Name.Matches(`_test\.go$`)).
		Report(`log an Error, or use a clone of the hub: the global hub's scopes mix concurrent events up`)
}

func argsByPosition(m dsl.Matcher) {
	m.Match(`len(os.Args) == $_`, `os.Args[$_] == $_`).
		Report(`an extra argument would start the server instead: parse them all and refuse the unknown`)
}

func redirect(m dsl.Matcher) {
	m.Match(`http.Redirect($*_)`, `http.RedirectHandler($*_)`).
		Report(`use api.RedirectTo: its Location works behind a path prefix`)
}

func maybeNilError(m dsl.Matcher) {
	m.Match(`if $*_; $err != nil || $_ { $*body }`, `if $*_; $_ || $err != nil { $*body }`,
		`if $err != nil || $_ { $*body }`, `if $_ || $err != nil { $*body }`).
		Where(m["err"].Type.Is(`error`) && (m["body"].Contains(`fmt.Fprintln($*_, $err)`) ||
			m["body"].Contains(`fmt.Errorf($*_, $err)`) || m["body"].Contains(`fmt.Fprintf($*_, $err)`))).
		Report(`$err can be nil here and prints as <nil>: handle the two cases apart`)
}

func httpMethod(m dsl.Matcher) {
	m.Match(`$r.Method == http.MethodConnect`, `$r.Method != http.MethodConnect`, `$r.Method == "CONNECT"`).
		Report(`the policy folds the method's case: compare CONNECT with strings.EqualFold`)
}

func htmlEscape(m dsl.Matcher) {
	m.Match(`$_.SetEscapeHTML(false)`).
		Report(`keep encoding/json's HTML escaping: responses can be opened in a browser`)
}
