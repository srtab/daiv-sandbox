package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

func newWS(t *testing.T) *Workspace {
	t.Helper()
	root := t.TempDir()
	return &Workspace{Root: root, Prune: DefaultPrune}
}

func put(t *testing.T, w *Workspace, rel, content string) {
	t.Helper()
	p := filepath.Join(w.Root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func code(e *api.FsError) string {
	if e == nil {
		return ""
	}
	return string(e.Code)
}

func paths(es []api.FsEntry) []string {
	out := []string{}
	for _, e := range es {
		out = append(out, e.Path)
	}
	return out
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPathValidation(t *testing.T) {
	w := newWS(t)
	for _, p := range []string{"relative", "/etc/passwd", "/workspace/../etc", "/workspace/a\nb", "/workspace/a\x00b", "/workspace/a\rb", "", "//workspace/x", "/workspacex/a"} {
		if got := code(w.Read(api.FsReadRequest{Path: p}).Error); got != "invalid_path" {
			t.Errorf("read %q: %q", p, got)
		}
		if got := code(w.Ls(api.FsLsRequest{Path: p}).Error); got != "invalid_path" {
			t.Errorf("ls %q: %q", p, got)
		}
		if got := code(w.Delete(api.FsDeleteRequest{Path: p}).Error); got != "invalid_path" {
			t.Errorf("delete %q: %q", p, got)
		}
	}
	for _, op := range []string{"read", "write", "edit", "delete"} {
		var e *api.FsError
		switch op {
		case "read":
			e = w.Read(api.FsReadRequest{Path: "/workspace"}).Error
		case "write":
			e = w.Write("/workspace", 0o644, strings.NewReader("x")).Error
		case "edit":
			e = w.Edit(api.FsEditRequest{Path: "/workspace/"}).Error
		case "delete":
			e = w.Delete(api.FsDeleteRequest{Path: "/workspace"}).Error
		}
		if code(e) != "invalid_path" {
			t.Errorf("%s on bare root: %q", op, code(e))
		}
	}
	for _, op := range []string{"ls", "grep", "glob"} {
		var e *api.FsError
		switch op {
		case "ls":
			e = w.Ls(api.FsLsRequest{Path: "/workspace"}).Error
		case "grep":
			e = w.Grep(api.FsGrepRequest{Pattern: "x", Path: "/workspace"}).Error
		case "glob":
			e = w.Glob(api.FsGlobRequest{Pattern: "*", Path: "/workspace"}).Error
		}
		if e != nil {
			t.Errorf("%s on root should be allowed: %v", op, e)
		}
	}
	if code(w.Ls(api.FsLsRequest{Path: "/workspace/tmp/../.."}).Error) != "invalid_path" {
		t.Error("traversal above workspace")
	}
}

func TestReadPaging(t *testing.T) {
	w := newWS(t)
	put(t, w, "repo/a.txt", "l1\nl2\nl3\nl4\nl5\n")
	r := w.Read(api.FsReadRequest{Path: "/workspace/repo/a.txt", Offset: 1, Limit: 2})
	eq(t, *r.Content, "l2\nl3")
	eq(t, *r.TotalLines, 5)
	eq(t, *r.EndLine, 3)
	eq(t, *r.Encoding, "utf-8")
	if r.Truncated || r.Error != nil {
		t.Fatalf("%+v", r)
	}
	r = w.Read(api.FsReadRequest{Path: "/workspace/repo/a.txt", Offset: 3, Limit: 5})
	eq(t, *r.Content, "l4\nl5")
	eq(t, *r.EndLine, 5)
	r = w.Read(api.FsReadRequest{Path: "/workspace/repo/a.txt"})
	eq(t, *r.EndLine, 5)
}

func TestReadDefaultsAndEdges(t *testing.T) {
	w := newWS(t)
	var sb strings.Builder
	for i := 0; i < 2500; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	put(t, w, "tmp/big.txt", sb.String())
	r := w.Read(api.FsReadRequest{Path: "/workspace/tmp/big.txt"})
	eq(t, *r.EndLine, 2000)
	eq(t, *r.TotalLines, 2500)

	put(t, w, "tmp/e.txt", "")
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/e.txt"})
	if !strings.Contains(strings.ToLower(*r.Content), "empty") || *r.Encoding != "utf-8" || r.TotalLines != nil || r.EndLine != nil {
		t.Fatalf("%+v", r)
	}

	put(t, w, "tmp/a.txt", "one\ntwo\n")
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/a.txt", Offset: 50, Limit: 10})
	eq(t, code(r.Error), "invalid_offset")
	if r.Content != nil || r.TotalLines != nil || r.Encoding != nil {
		t.Fatalf("%+v", r)
	}

	eq(t, code(w.Read(api.FsReadRequest{Path: "/workspace/tmp/nope"}).Error), "not_found")
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp"})
	eq(t, code(r.Error), "is_a_directory")
	if !strings.Contains(r.Error.Message, "use fs/ls") {
		t.Fatal(r.Error.Message)
	}

	put(t, w, "tmp/crlf.txt", "a\r\nb\rc\n")
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/crlf.txt"})
	eq(t, *r.Content, "a\nb\nc")
	eq(t, *r.TotalLines, 3)
}

func TestReadByteCap(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/huge.txt", strings.Repeat("a", 600000))
	r := w.Read(api.FsReadRequest{Path: "/workspace/tmp/huge.txt"})
	if !r.Truncated || *r.EndLine != 0 || len(*r.Content) > 512000 || !strings.HasSuffix(*r.Content, "to read the rest.]") {
		t.Fatalf("truncated=%v end=%v len=%d", r.Truncated, *r.EndLine, len(*r.Content))
	}
	eq(t, *r.TotalLines, 1)

	put(t, w, "tmp/off.txt", "x\n"+strings.Repeat("a", 600000))
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/off.txt", Offset: 1})
	eq(t, *r.EndLine, 1)

	put(t, w, "tmp/exact.txt", strings.Repeat("a", 512000))
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/exact.txt"})
	if r.Truncated || len(*r.Content) != 512000 {
		t.Fatal("exact cap must not truncate")
	}

	put(t, w, "tmp/euro.txt", strings.Repeat("€", 512000))
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/euro.txt"})
	if !r.Truncated || len(*r.Content) > 512000 || !utf8.ValidString(*r.Content) {
		t.Fatalf("multibyte cut: %d valid=%v", len(*r.Content), utf8.ValidString(*r.Content))
	}

	var lines []string
	for i := 0; i < 400; i++ {
		lines = append(lines, fmt.Sprintf("%04d", i)+strings.Repeat("x", 5996))
	}
	put(t, w, "tmp/lines.txt", strings.Join(lines, "\n"))
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/lines.txt", Limit: 100})
	cut := strings.TrimSuffix(*r.Content, readTruncMarker)
	if !r.Truncated || *r.TotalLines != 400 || *r.EndLine <= 0 || *r.EndLine >= 100 ||
		!strings.HasPrefix(cut, strings.Join(lines[:*r.EndLine], "\n")) ||
		len(cut) <= len(strings.Join(lines[:*r.EndLine], "\n")) {
		t.Fatalf("end=%d", *r.EndLine)
	}
}

func TestReadBinary(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/b.bin", "\x00\xff")
	r := w.Read(api.FsReadRequest{Path: "/workspace/tmp/b.bin"})
	b, _ := base64.StdEncoding.DecodeString(*r.Content)
	if *r.Encoding != "base64" || string(b) != "\x00\xff" || r.TotalLines != nil || r.EndLine != nil || r.Truncated {
		t.Fatalf("%+v", r)
	}
	put(t, w, "tmp/exact.bin", strings.Repeat("\xff", 512000))
	eq(t, *w.Read(api.FsReadRequest{Path: "/workspace/tmp/exact.bin"}).Encoding, "base64")
	put(t, w, "tmp/big.bin", strings.Repeat("\xff", 512001))
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/big.bin"})
	eq(t, code(r.Error), "too_large")
	if r.Content != nil || !strings.Contains(r.Error.Message, "exceeds maximum preview size") {
		t.Fatalf("%+v", r)
	}
}

func TestGrepCapAndPrune(t *testing.T) {
	w := newWS(t)
	var sb strings.Builder
	for i := 0; i < 250; i++ {
		sb.WriteString("hit\n")
	}
	put(t, w, "tmp/many.txt", sb.String())
	g := w.Grep(api.FsGrepRequest{Pattern: "hit", Path: "/workspace/tmp"})
	eq(t, len(g.Matches), 200)
	if !g.Truncated {
		t.Fatal("expected truncated")
	}

	put(t, w, "tmp/exact.txt", strings.Repeat("hit\n", 200))
	w2 := newWS(t)
	put(t, w2, "tmp/exact.txt", strings.Repeat("hit\n", 200))
	g = w2.Grep(api.FsGrepRequest{Pattern: "hit", Path: "/workspace/tmp"})
	eq(t, len(g.Matches), 200)
	if g.Truncated {
		t.Fatal("exactly at cap must not truncate")
	}

	w3 := newWS(t)
	put(t, w3, "tmp/.git/c.txt", "NEEDLE\n")
	put(t, w3, "tmp/src/__pycache__/x.txt", "NEEDLE\n")
	put(t, w3, "tmp/src/mypkg.egg-info/PKG.txt", "NEEDLE\n")
	put(t, w3, "tmp/vendor/v.txt", "NEEDLE\n")
	put(t, w3, "tmp/node_modules/n.txt", "NEEDLE\n")
	put(t, w3, "tmp/src/keep.txt", "NEEDLE\n")
	g = w3.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp"})
	got := []string{}
	for _, m := range g.Matches {
		got = append(got, m.Path)
	}
	eq(t, got, []string{"/workspace/tmp/node_modules/n.txt", "/workspace/tmp/src/keep.txt", "/workspace/tmp/vendor/v.txt"})
	g = w3.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp", Exclude: []string{"vendor"}})
	got = got[:0]
	for _, m := range g.Matches {
		got = append(got, m.Path)
	}
	eq(t, got, []string{"/workspace/tmp/node_modules/n.txt", "/workspace/tmp/src/keep.txt"})

	w4 := newWS(t)
	put(t, w4, "tmp/.ruff_cache/only.txt", "NEEDLE\n")
	g = w4.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp"})
	if g.Error != nil || len(g.Matches) != 0 {
		t.Fatalf("%+v", g)
	}
}

func TestGrepSingleFileGlobBinaryAndUnreadable(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/single.txt", "alpha\nNEEDLE here\r\nomega\n")
	g := w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp/single.txt"})
	eq(t, fmt.Sprint(g.Matches), fmt.Sprint([]api.FsGrepMatch{{Path: "/workspace/tmp/single.txt", Line: 2, Text: "NEEDLE here"}}))

	put(t, w, "tmp/a.py", "NEEDLE\n")
	put(t, w, "tmp/b.txt", "NEEDLE\n")
	put(t, w, "tmp/bin.dat", "NEEDLE\x00\n")
	glob := "*.py"
	g = w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp", Glob: &glob})
	eq(t, len(g.Matches), 1)
	eq(t, g.Matches[0].Path, "/workspace/tmp/a.py")
	g = w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp"})
	for _, m := range g.Matches {
		if strings.HasSuffix(m.Path, "bin.dat") {
			t.Fatal("binary file reported")
		}
	}

	eq(t, code(w.Grep(api.FsGrepRequest{Pattern: "x", Path: "/workspace/nope"}).Error), "not_found")

	put(t, w, "tmp/locked.txt", "NEEDLE locked\n")
	if err := os.Chmod(filepath.Join(w.Root, "tmp/locked.txt"), 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(filepath.Join(w.Root, "tmp/locked.txt")); err == nil {
		f.Close()
		t.Skip("running as a user that bypasses file permissions")
	}
	g = w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp"})
	eq(t, len(g.Matches), 3)
	eq(t, code(g.Error), "exec_failed")
	eq(t, g.Error.Message, "skipped 1 file(s) that could not be read, such as /workspace/tmp/locked.txt")
	g = w.Grep(api.FsGrepRequest{Pattern: "absent", Path: "/workspace/tmp"})
	eq(t, g.Error.Message, "skipped 1 file(s) that could not be read, such as /workspace/tmp/locked.txt; no other file matches")
	eq(t, code(w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp/locked.txt"}).Error), "permission_denied")
}

func TestGrepClipsLongLines(t *testing.T) {
	rep := strings.Repeat
	for _, c := range []struct{ name, line, want string }{
		{"at the limit", "HIT" + rep("é", 1997), "HIT" + rep("é", 1997)},
		{"match at the start", "HIT" + rep("é", 1998), "HIT" + rep("é", 1897) + " [101 chars clipped]"},
		{"match in the middle", rep("é", 5000) + "HIT" + rep("ü", 5000), "[4050 chars clipped] " + rep("é", 950) + "HIT" + rep("ü", 947) + " [4053 chars clipped]"},
		{"match at the end", rep("é", 5000) + "HIT", "[3103 chars clipped] " + rep("é", 1897) + "HIT"},
		{"invalid UTF-8", rep("\xff", 3000) + "HIT", "[1103 chars clipped] " + rep("\ufffd", 1897) + "HIT"},
	} {
		g := wsWith(t, map[string]string{"tmp/a.txt": c.line + "\n"}).Grep(api.FsGrepRequest{Pattern: "H.T", Path: "/workspace/tmp"})
		if g.Error != nil || len(g.Matches) != 1 || g.Matches[0].Text != c.want {
			t.Errorf("%s: got %.200v", c.name, g)
		}
	}
}

func TestGrepFullReplyFitsAMessage(t *testing.T) {
	dir := "tmp/" + strings.Repeat(strings.Repeat("d", 250)+"/", 4)
	a := newAgent(t)
	put(t, a.ws, dir+"min.js", strings.Repeat(strings.Repeat("<", 30_000)+"\n", grepMatchCap+1))
	var g api.FsGrepResponse
	if err := call(t, pipeAttach(t, a), wire.OpFsGrep, api.FsGrepRequest{Pattern: "<", Path: "/workspace/tmp"}, &g); err != nil {
		t.Fatal(err)
	}
	eq(t, len(g.Matches), grepMatchCap)
}

func TestGrepGlobSkipsUnreadable(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a.py", "NEEDLE\n")
	put(t, w, "tmp/locked.txt", "NEEDLE locked\n")
	locked := filepath.Join(w.Root, "tmp/locked.txt")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(locked); err == nil {
		f.Close()
		t.Skip("running as a user that bypasses file permissions")
	}
	glob := "*.py"
	g := w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp", Glob: &glob})
	if g.Error != nil {
		t.Fatalf("grep failed: %+v", g.Error)
	}
	eq(t, len(g.Matches), 1)
	eq(t, g.Matches[0].Path, "/workspace/tmp/a.py")
}

func lockDir(t *testing.T, w *Workspace, rel string) {
	t.Helper()
	dir := filepath.Join(w.Root, rel)
	if err := os.Chmod(dir, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("running as a user that bypasses directory permissions")
	}
}

func TestGrepUnreadableDirectory(t *testing.T) {
	a := newAgent(t)
	put(t, a.ws, "tmp/locked/a.txt", "hidden\nshared\n")
	put(t, a.ws, "tmp/public/b.txt", "shared\n")
	lockDir(t, a.ws, "tmp/locked")

	s := pipeAttach(t, a)
	grep := func(pattern string, exclude ...string) api.FsGrepResponse {
		t.Helper()
		req := api.FsGrepRequest{Pattern: pattern, Path: "/workspace/tmp", Exclude: exclude}
		var g api.FsGrepResponse
		if err := call(t, s, wire.OpFsGrep, req, &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	const warning = "skipped 1 directory that could not be read, such as /workspace/tmp/locked"
	g := grep("hidden")
	eq(t, len(g.Matches), 0)
	eq(t, code(g.Error), "exec_failed")
	eq(t, g.Error.Message, warning+"; no other file matches")

	g = grep("shared")
	eq(t, len(g.Matches), 1)
	eq(t, g.Matches[0].Path, "/workspace/tmp/public/b.txt")
	eq(t, code(g.Error), "exec_failed")
	eq(t, g.Error.Message, warning)
	eq(t, g.Truncated, false)

	g = grep("shared", "locked")
	eq(t, len(g.Matches), 1)
	eq(t, code(g.Error), "")

	put(t, a.ws, "tmp/public/many.txt", strings.Repeat("shared\n", grepMatchCap))
	g = grep("shared", "locked")
	eq(t, len(g.Matches), grepMatchCap)
	eq(t, g.Truncated, true)
	eq(t, code(g.Error), "")

	put(t, a.ws, "tmp/public/private/c.txt", "hidden\n")
	lockDir(t, a.ws, "tmp/public/private")
	if err := os.Chmod(filepath.Join(a.ws.Root, "tmp/public/many.txt"), 0); err != nil {
		t.Fatal(err)
	}
	g = grep("shared")
	eq(t, len(g.Matches), 1)
	eq(t, code(g.Error), "exec_failed")
	eq(t, g.Error.Message, "skipped 1 file(s) that could not be read, such as /workspace/tmp/public/many.txt; "+
		"skipped 2 directories that could not be read, such as /workspace/tmp/locked")
}

func TestGrepInvalidPattern(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a.txt", "x\n")
	for _, p := range []string{"(", `(a)\1`} {
		g := w.Grep(api.FsGrepRequest{Pattern: p, Path: "/workspace/tmp"})
		eq(t, code(g.Error), "invalid_pattern")
		if g.Matches == nil {
			t.Fatal("matches must be non-nil")
		}
	}
	g := w.Grep(api.FsGrepRequest{Pattern: "", Path: "/workspace/tmp"})
	eq(t, len(g.Matches), 1)
}

func TestGlob(t *testing.T) {
	w := newWS(t)
	for _, f := range []string{
		"tmp/top.py", "tmp/sub/deep.py", "tmp/src/a.py", "tmp/src/ab.py", "tmp/src/x/b.py",
		"tmp/a.txt", "tmp/b.txt", "tmp/c.txt", "tmp/[", "tmp/.git/hook.py", "tmp/__pycache__/m.py",
		"tmp/pkg.egg-info/i.py", "tmp/node_modules/dep/index.py",
	} {
		put(t, w, f, "x")
	}
	glob := func(pat string, excl ...string) []string {
		r := w.Glob(api.FsGlobRequest{Pattern: pat, Path: "/workspace/tmp", Exclude: excl})
		if r.Error != nil {
			t.Fatalf("%s: %v", pat, r.Error)
		}
		return paths(r.Matches)
	}
	eq(t, glob("**/*.py"), []string{
		"/workspace/tmp/node_modules/dep/index.py", "/workspace/tmp/src/a.py", "/workspace/tmp/src/ab.py",
		"/workspace/tmp/src/x/b.py", "/workspace/tmp/sub/deep.py", "/workspace/tmp/top.py",
	})
	eq(t, glob("src/?.py"), []string{"/workspace/tmp/src/a.py"})
	eq(t, glob("[ab].txt"), []string{"/workspace/tmp/a.txt", "/workspace/tmp/b.txt"})
	eq(t, glob("[!a].txt"), []string{"/workspace/tmp/b.txt", "/workspace/tmp/c.txt"})
	eq(t, glob("*.py"), []string{"/workspace/tmp/top.py"})
	eq(t, glob("["), []string{"/workspace/tmp/["})
	eq(t, glob("**/*.py", "node_modules", "sub"), []string{
		"/workspace/tmp/src/a.py", "/workspace/tmp/src/ab.py", "/workspace/tmp/src/x/b.py", "/workspace/tmp/top.py",
	})
	eq(t, glob("src/*"), []string{"/workspace/tmp/src/a.py", "/workspace/tmp/src/ab.py", "/workspace/tmp/src/x"})

	r := w.Glob(api.FsGlobRequest{Pattern: "*", Path: "/workspace/tmp"})
	for _, e := range r.Matches {
		if e.Path == "/workspace/tmp/sub" && !e.IsDir {
			t.Fatal("sub should be a dir")
		}
	}

	eq(t, code(w.Glob(api.FsGlobRequest{Pattern: "*", Path: "/workspace/nope"}).Error), "not_found")
	eq(t, code(w.Glob(api.FsGlobRequest{Pattern: "*", Path: "/workspace/tmp/top.py"}).Error), "not_a_directory")
}

func TestGlobUnreadableDirectory(t *testing.T) {
	w := wsWith(t, map[string]string{
		"tmp/locked/a.py": "x", "tmp/public/b.py": "x", "tmp/public/private/c.txt": "x", "tmp/top.py": "x",
	})
	lockDir(t, w, "tmp/locked")
	const warning = "skipped 1 directory that could not be read, such as /workspace/tmp/locked"
	for _, c := range []struct {
		pattern string
		exclude []string
		want    []string
		message string
	}{
		{pattern: "**/a.py", message: warning + "; no other path matches"},
		{pattern: "**/*.py", want: []string{"public/b.py", "top.py"}, message: warning},
		{pattern: "*/*.py", want: []string{"public/b.py"}, message: warning},
		{pattern: "[lp]*/*.py", want: []string{"public/b.py"}, message: warning},
		{pattern: "**/*.py", exclude: []string{"locked"}, want: []string{"public/b.py", "top.py"}},
		{pattern: "*.py", want: []string{"top.py"}},
		{pattern: "public/**/*.py", want: []string{"public/b.py"}},
		{pattern: "loc*", want: []string{"locked"}},
	} {
		r := w.Glob(api.FsGlobRequest{Pattern: c.pattern, Path: "/workspace/tmp", Exclude: c.exclude})
		var want []string
		for _, p := range c.want {
			want = append(want, "/workspace/tmp/"+p)
		}
		var wantErr *api.FsError
		if c.message != "" {
			wantErr = &api.FsError{Code: api.FsExecFailed, Message: c.message}
		}
		if got := paths(r.Matches); !slices.Equal(got, want) || !reflect.DeepEqual(r.Error, wantErr) {
			t.Errorf("%s (exclude %v): got %v, %+v; want %v, %+v", c.pattern, c.exclude, got, r.Error, want, wantErr)
		}
	}

	lockDir(t, w, "tmp/public/private")
	r := w.Glob(api.FsGlobRequest{Pattern: "**/*.py", Path: "/workspace/tmp"})
	eq(t, r.Error.Message, "skipped 2 directories that could not be read, such as /workspace/tmp/locked")
}

func TestGlobMatchesAcrossSeparators(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a/b": "x", "tmp/a/c/d": "x", "tmp/z/b": "x"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "a[!x]b", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/a/b"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "a/*/d", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/a/c/d"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "a/**", Path: "/workspace/tmp"}).Matches),
		[]string{"/workspace/tmp/a/b", "/workspace/tmp/a/c", "/workspace/tmp/a/c/d"})
}

func TestWalkIgnoresVanishedDirectory(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a/x": "x", "tmp/b/y": "x"})
	var seen []string
	skipped := w.walk("/workspace/tmp", filepath.Join(w.Root, "tmp"), nil, func(rel string, _ fs.DirEntry) error {
		seen = append(seen, rel)
		if rel == "a" {
			return os.RemoveAll(filepath.Join(w.Root, "tmp/a"))
		}
		return nil
	})
	eq(t, seen, []string{"a", "b", "b/y"})
	eq(t, skipped.count, 0)
}

func TestSearchFromSymlinkedDirectory(t *testing.T) {
	w := wsWith(t, map[string]string{"repo/pkg/sub/a.txt": "NEEDLE\n", "repo/other/b.txt": "NEEDLE\n", "tmp/keep": ""})
	for link, target := range map[string]string{
		"tmp/link": "../repo/pkg", "tmp/chain": "link", "repo/pkg/nested": "../other",
	} {
		if err := os.Symlink(target, filepath.Join(w.Root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, root := range []string{"/workspace/tmp/link", "/workspace/tmp/link/", "/workspace/tmp/chain", "/workspace/tmp/link/sub"} {
		want := strings.TrimSuffix(strings.TrimSuffix(root, "/"), "/sub") + "/sub/a.txt"
		g := w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: root})
		if len(g.Matches) != 1 || g.Matches[0].Path != want || g.Error != nil {
			t.Errorf("grep %s: got %+v, %+v; want %s", root, g.Matches, g.Error, want)
		}
		r := w.Glob(api.FsGlobRequest{Pattern: "**/*.txt", Path: root})
		if got := paths(r.Matches); !slices.Equal(got, []string{want}) || r.Error != nil {
			t.Errorf("glob %s: got %v, %+v; want %s", root, got, r.Error, want)
		}
	}

	lockDir(t, w, "repo/pkg/sub")
	const warning = "skipped 1 directory that could not be read, such as /workspace/tmp/link/sub"
	eq(t, w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp/link"}).Error.Message, warning+"; no other file matches")
	eq(t, w.Glob(api.FsGlobRequest{Pattern: "**/*.txt", Path: "/workspace/tmp/link"}).Error.Message, warning+"; no other path matches")
}

func TestLs(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/top.py", "x")
	put(t, w, "tmp/sub/deep.py", "y")
	put(t, w, "tmp/.hidden", "z")
	if err := os.Symlink("sub", filepath.Join(w.Root, "tmp/link")); err != nil {
		t.Fatal(err)
	}
	r := w.Ls(api.FsLsRequest{Path: "/workspace/tmp/"})
	eq(t, fmt.Sprint(r.Entries), fmt.Sprint([]api.FsEntry{
		{Path: "/workspace/tmp/.hidden"}, {Path: "/workspace/tmp/link"},
		{Path: "/workspace/tmp/sub", IsDir: true}, {Path: "/workspace/tmp/top.py"},
	}))
	empty := w.Ls(api.FsLsRequest{Path: "/workspace/tmp/sub/"})
	eq(t, len(empty.Entries), 1)
	if err := os.Mkdir(filepath.Join(w.Root, "tmp/emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(w.Ls(api.FsLsRequest{Path: "/workspace/tmp/emptydir"}))
	eq(t, string(b), `{"entries":[],"error":null}`)
	eq(t, code(w.Ls(api.FsLsRequest{Path: "/workspace/tmp/missing"}).Error), "not_found")
	eq(t, code(w.Ls(api.FsLsRequest{Path: "/workspace/tmp/top.py"}).Error), "not_a_directory")
}

func TestLsNonUTF8Name(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a\xffb", "x")
	r := w.Ls(api.FsLsRequest{Path: "/workspace/tmp"})
	b, err := json.Marshal(r)
	if err != nil || !json.Valid(b) {
		t.Fatalf("%v %s", err, b)
	}
	if len(r.Entries) != 1 || !strings.Contains(r.Entries[0].Path, "�") || !utf8.ValidString(r.Entries[0].Path) {
		t.Fatalf("%v", r.Entries)
	}
}

func TestWrite(t *testing.T) {
	w := newWS(t)
	r := w.Write("/workspace/tmp/nested/dir/f.txt", 0o644, strings.NewReader("hi\n"))
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	data, _ := os.ReadFile(filepath.Join(w.Root, "tmp/nested/dir/f.txt"))
	eq(t, string(data), "hi\n")
	info, _ := os.Stat(filepath.Join(w.Root, "tmp/nested/dir/f.txt"))
	eq(t, info.Mode().Perm(), os.FileMode(0o644))

	r = w.Write("/workspace/tmp/nested/dir/f.txt", 0o644, strings.NewReader("again"))
	eq(t, code(r.Error), "already_exists")
	data, _ = os.ReadFile(filepath.Join(w.Root, "tmp/nested/dir/f.txt"))
	eq(t, string(data), "hi\n")

	if w.Write("/workspace/tmp/run.sh", 0o700, strings.NewReader("#!/bin/sh\n")).Error != nil {
		t.Fatal("write")
	}
	info, _ = os.Stat(filepath.Join(w.Root, "tmp/run.sh"))
	eq(t, info.Mode().Perm(), os.FileMode(0o755))
	if w.Write("/workspace/tmp/priv", 0o000, strings.NewReader("")).Error != nil {
		t.Fatal("write")
	}
	info, _ = os.Stat(filepath.Join(w.Root, "tmp/priv"))
	eq(t, info.Mode().Perm(), os.FileMode(0o644))

	eq(t, code(w.Write("/workspace/tmp/nested/dir/f.txt/x", 0o644, strings.NewReader("")).Error), "exec_failed")
	eq(t, code(w.Write("/etc/x", 0o644, strings.NewReader("")).Error), "invalid_path")

	b, _ := json.Marshal(w.Write("/workspace/tmp/ok", 0o644, strings.NewReader("")))
	eq(t, string(b), `{"error":null,"ok":true}`)
}

func TestEditOccurrences(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a.txt", "foo bar foo\n")
	r := w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "foo", New: "baz"})
	eq(t, code(r.Error), "multiple_occurrences")
	if !strings.HasPrefix(r.Error.Message, "String appears 2 times") {
		t.Fatal(r.Error.Message)
	}
	r = w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "foo", New: "baz", ReplaceAll: true})
	if r.Error != nil || *r.Occurrences != 2 {
		t.Fatalf("%+v", r)
	}
	data, _ := os.ReadFile(filepath.Join(w.Root, "tmp/a.txt"))
	eq(t, string(data), "baz bar baz\n")
	r = w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "nope", New: "x"})
	eq(t, code(r.Error), "string_not_found")
	eq(t, r.Error.Message, "string_not_found")
	r = w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "bar", New: "q"})
	if r.Error != nil || *r.Occurrences != 1 {
		t.Fatalf("%+v", r)
	}

	eq(t, code(w.Edit(api.FsEditRequest{Path: "/workspace/tmp/missing", Old: "a", New: "b"}).Error), "not_found")
	eq(t, code(w.Edit(api.FsEditRequest{Path: "/workspace/tmp", Old: "a", New: "b"}).Error), "is_a_directory")
	put(t, w, "tmp/bin", "\xff\xfe")
	eq(t, code(w.Edit(api.FsEditRequest{Path: "/workspace/tmp/bin", Old: "a", New: "b"}).Error), "not_a_text_file")
}

func TestEditCRLFAndEOFHint(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/crlf.txt", "a\r\nb\r\nc\r\n")
	r := w.Edit(api.FsEditRequest{Path: "/workspace/tmp/crlf.txt", Old: "a\nb", New: "x\ny"})
	if r.Error != nil || *r.Occurrences != 1 {
		t.Fatalf("%+v", r)
	}
	data, _ := os.ReadFile(filepath.Join(w.Root, "tmp/crlf.txt"))
	eq(t, string(data), "x\r\ny\r\nc\r\n")

	put(t, w, "tmp/noeol.txt", "alpha\nbeta")
	r = w.Edit(api.FsEditRequest{Path: "/workspace/tmp/noeol.txt", Old: "beta\n", New: "gamma\n"})
	eq(t, code(r.Error), "string_not_found")
	if !strings.Contains(r.Error.Message, "does not end with a newline") {
		t.Fatal(r.Error.Message)
	}
}

func TestEditBumpsMtime(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a.txt", "one")
	p := filepath.Join(w.Root, "tmp/a.txt")
	old := os.FileMode(0o600)
	_ = os.Chmod(p, old)
	past := mustTime(t)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	if r := w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "one", New: "two"}); r.Error != nil {
		t.Fatal(r.Error)
	}
	info, _ := os.Stat(p)
	if !info.ModTime().After(past) || info.Mode().Perm() != 0o644 {
		t.Fatalf("%v %v", info.ModTime(), info.Mode())
	}
}

func TestDeleteMissing(t *testing.T) {
	w := newWS(t)
	r := w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp/nope"})
	if r.Removed || r.Error != nil {
		t.Fatalf("%+v", r)
	}
	b, _ := json.Marshal(r)
	eq(t, string(b), `{"removed":false,"error":null,"ok":true}`)

	put(t, w, "tmp/f.txt", "x")
	r = w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp/f.txt"})
	if !r.Removed || r.Error != nil {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(w.Root, "tmp/f.txt")); err == nil {
		t.Fatal("still exists")
	}

	r = w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp"})
	eq(t, code(r.Error), "is_a_directory")
	if r.Removed {
		t.Fatal("removed a directory")
	}
}

func mustTime(t *testing.T) time.Time {
	t.Helper()
	return time.Now().Add(-48 * time.Hour)
}

func TestFsReadHugeLimitDoesNotOverflow(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a.txt", "a\nb\nc\n")
	r := w.Read(api.FsReadRequest{Path: "/workspace/tmp/a.txt", Offset: 1, Limit: math.MaxInt64})
	eq(t, *r.Content, "b\nc")
	eq(t, *r.EndLine, 3)
	r = w.Read(api.FsReadRequest{Path: "/workspace/tmp/a.txt", Offset: math.MaxInt64, Limit: math.MaxInt64})
	eq(t, code(r.Error), "invalid_offset")
}

func wsWith(t *testing.T, files map[string]string) *Workspace {
	t.Helper()
	w := newWS(t)
	for k, v := range files {
		put(t, w, k, v)
	}
	return w
}

func TestFsWriteThenReadRoundtrip(t *testing.T) {
	w := newWS(t)
	if r := w.Write("/workspace/tmp/note.txt", 0o644, strings.NewReader("from-agent\n")); r.Error != nil {
		t.Fatal(r.Error)
	}
	eq(t, *w.Read(api.FsReadRequest{Path: "/workspace/tmp/note.txt"}).Content, "from-agent")
}

func TestFsWriteAcceptsRepoSubdir(t *testing.T) {
	w := newWS(t)
	if r := w.Write("/workspace/repo/sub/x.py", 0o644, strings.NewReader("x")); r.Error != nil {
		t.Fatal(r.Error)
	}
}

func TestFsWriteRejectsOutsideWorkspace(t *testing.T) {
	w := newWS(t)
	for _, p := range []string{"/etc/passwd", "/workspace", "/workspace/", "/workspacerepo/x", "/tmp/x"} {
		eq(t, code(w.Write(p, 0o644, strings.NewReader("x")).Error), "invalid_path")
	}
}

func TestFsWriteConflictReturnsQuietError(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.txt": "old"})
	r := w.Write("/workspace/tmp/a.txt", 0o644, strings.NewReader("new"))
	eq(t, code(r.Error), "already_exists")
	if !strings.Contains(r.Error.Message, "already exists") {
		t.Fatal(r.Error.Message)
	}
}

func TestFsLsReturnsEntries(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.py": "x", "tmp/sub/b.py": "y"})
	r := w.Ls(api.FsLsRequest{Path: "/workspace/tmp"})
	eq(t, fmt.Sprint(r.Entries), fmt.Sprint([]api.FsEntry{{Path: "/workspace/tmp/a.py"}, {Path: "/workspace/tmp/sub", IsDir: true}}))
}

func TestFsDirEndpointsRejectTraversal(t *testing.T) {
	w := newWS(t)
	for _, p := range []string{"/workspace/tmp/../..", "/workspace/../etc", "/etc"} {
		eq(t, code(w.Ls(api.FsLsRequest{Path: p}).Error), "invalid_path")
		eq(t, code(w.Grep(api.FsGrepRequest{Pattern: "x", Path: p}).Error), "invalid_path")
		eq(t, code(w.Glob(api.FsGlobRequest{Pattern: "*", Path: p}).Error), "invalid_path")
	}
}

func TestFsLsMissingReturnsNotFound(t *testing.T) {
	w := newWS(t)
	r := w.Ls(api.FsLsRequest{Path: "/workspace/tmp/missing"})
	eq(t, code(r.Error), "not_found")
	eq(t, len(r.Entries), 0)
}

func TestFsLsOnFileReturnsNotADirectory(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/f.txt": "x"})
	eq(t, code(w.Ls(api.FsLsRequest{Path: "/workspace/tmp/f.txt"}).Error), "not_a_directory")
}

func TestFsLsInvalidPathReturns200InvalidPath(t *testing.T) {
	w := newWS(t)
	eq(t, code(w.Ls(api.FsLsRequest{Path: "relative"}).Error), "invalid_path")
}

func TestFsReadDirectoryReturnsIsADirectory(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/f.txt": "x"})
	eq(t, code(w.Read(api.FsReadRequest{Path: "/workspace/tmp"}).Error), "is_a_directory")
}

func TestFsDeleteReportsRemovedFlag(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/f.txt": "x"})
	eq(t, w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp/f.txt"}).Removed, true)
	eq(t, w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp/f.txt"}).Removed, false)
}

func TestFsDeleteDirectoryReturnsIsADirectory(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/d/f.txt": "x"})
	eq(t, code(w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp/d"}).Error), "is_a_directory")
}

func TestFsDeleteRejectsOutsideWorkspaceAndBareRoot(t *testing.T) {
	w := newWS(t)
	for _, p := range []string{"/etc/passwd", "/workspace"} {
		eq(t, code(w.Delete(api.FsDeleteRequest{Path: p}).Error), "invalid_path")
	}
}

func TestFsGrepMissingDirectoryReturnsNotFound(t *testing.T) {
	w := newWS(t)
	g := w.Grep(api.FsGrepRequest{Pattern: "x", Path: "/workspace/repo/.cursor/skills"})
	eq(t, code(g.Error), "not_found")
	eq(t, len(g.Matches), 0)
}

func TestFsGrepInvalidPatternReturnsInvalidPatternCode(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.txt": "x"})
	eq(t, code(w.Grep(api.FsGrepRequest{Pattern: "(", Path: "/workspace/tmp"}).Error), "invalid_pattern")
}

func TestFsGrepCapBoundaries(t *testing.T) {
	for _, tc := range []struct {
		n         int
		truncated bool
	}{{199, false}, {200, false}, {201, true}} {
		w := wsWith(t, map[string]string{"tmp/m.txt": strings.Repeat("hit\n", tc.n)})
		g := w.Grep(api.FsGrepRequest{Pattern: "hit", Path: "/workspace/tmp"})
		eq(t, len(g.Matches), min(tc.n, 200))
		eq(t, g.Truncated, tc.truncated)
	}
}

func TestFsGlobUnbalancedBracketIsLiteral(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/[": "x", "tmp/a.py": "x"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "[", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/["})
}

func TestFsGlobFiltersByPattern(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.py": "x", "tmp/b.txt": "x", "tmp/sub/c.py": "x"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "*.py", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/a.py"})
}

func TestFsGlobCharClasses(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.py": "x", "tmp/b.py": "x", "tmp/c.py": "x"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "[ab].py", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/a.py", "/workspace/tmp/b.py"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "[!a]*.py", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/b.py", "/workspace/tmp/c.py"})
}

func TestFsGlobMissingDirectoryReturnsNotFound(t *testing.T) {
	w := newWS(t)
	r := w.Glob(api.FsGlobRequest{Pattern: "**/*", Path: "/workspace/repo/.cursor/skills"})
	eq(t, code(r.Error), "not_found")
	eq(t, len(r.Matches), 0)
}

func TestFsGlobResultsAreSorted(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/c.py": "x", "tmp/a.py": "x", "tmp/b.py": "x"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "*.py", Path: "/workspace/tmp"}).Matches),
		[]string{"/workspace/tmp/a.py", "/workspace/tmp/b.py", "/workspace/tmp/c.py"})
}

func TestGlobToRegexTable(t *testing.T) {
	for _, c := range []struct {
		pat, s string
		want   bool
	}{
		{"*.py", "a.py", true}, {"*.py", "a.txt", false}, {"*.py", "sub/a.py", false},
		{"**/*.py", "x/y/a.py", true}, {"**/*.py", "a.py", true}, {"a?c", "abc", true}, {"a?c", "ac", false},
		{"[!x]file", "yfile", true}, {"[!x]file", "xfile", false},
	} {
		re, err := globRegexp(c.pat)
		if err != nil || re.MatchString(c.s) != c.want {
			t.Errorf("%q vs %q: want %v err %v", c.pat, c.s, c.want, err)
		}
	}
}

func TestFsReadMissingFile(t *testing.T) {
	w := newWS(t)
	eq(t, code(w.Read(api.FsReadRequest{Path: "/workspace/tmp/x"}).Error), "not_found")
}

func TestFsReadEmptyFile(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/e.txt": ""})
	r := w.Read(api.FsReadRequest{Path: "/workspace/tmp/e.txt"})
	if *r.Encoding != "utf-8" || r.TotalLines != nil || r.EndLine != nil || r.Truncated {
		t.Fatalf("%+v", r)
	}
}

func TestFsReadReportsLineWindow(t *testing.T) {
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	w := wsWith(t, map[string]string{"tmp/a.txt": strings.Join(lines, "\n")})
	for _, c := range []struct {
		off, lim int
		content  string
		end      int
	}{{2, 3, "line 3\nline 4\nline 5", 5}, {7, 5, "line 8\nline 9\nline 10", 10}} {
		r := w.Read(api.FsReadRequest{Path: "/workspace/tmp/a.txt", Offset: c.off, Limit: c.lim})
		eq(t, *r.Content, c.content)
		eq(t, *r.TotalLines, 10)
		eq(t, *r.EndLine, c.end)
		eq(t, r.Truncated, false)
	}
}

func TestFsEditStringNotFound(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.txt": "hello"})
	eq(t, code(w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "zzz", New: "y"}).Error), "string_not_found")
}

func TestFsEditDirectoryReturnsIsADirectory(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/d/f": "x"})
	eq(t, code(w.Edit(api.FsEditRequest{Path: "/workspace/tmp/d", Old: "a", New: "b"}).Error), "is_a_directory")
}

func TestFsEditSuccessReturnsCount(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.txt": "hello world"})
	r := w.Edit(api.FsEditRequest{Path: "/workspace/tmp/a.txt", Old: "world", New: "there"})
	eq(t, *r.Occurrences, 1)
}

func TestEditRoundtripAndBashSeesIt(t *testing.T) {
	w := wsWith(t, map[string]string{"repo/README.md": "# workspace test\n"})
	if r := w.Edit(api.FsEditRequest{Path: "/workspace/repo/README.md", Old: "workspace", New: "edited"}); r.Error != nil {
		t.Fatal(r.Error)
	}
	data, _ := os.ReadFile(filepath.Join(w.Root, "repo/README.md"))
	eq(t, string(data), "# edited test\n")
}

func TestLsAndGlobRoundtrip(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/top.py": "x", "tmp/sub/deep.py": "y"})
	ls := w.Ls(api.FsLsRequest{Path: "/workspace/tmp"})
	eq(t, fmt.Sprint(ls.Entries), fmt.Sprint([]api.FsEntry{{Path: "/workspace/tmp/sub", IsDir: true}, {Path: "/workspace/tmp/top.py"}}))
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "**/*.py", Path: "/workspace/tmp"}).Matches),
		[]string{"/workspace/tmp/sub/deep.py", "/workspace/tmp/top.py"})
}

func TestFsOpsSpanRepoSkillsTmp(t *testing.T) {
	w := newWS(t)
	for _, d := range []string{"repo", "skills", "tmp"} {
		p := "/workspace/" + d + "/f.txt"
		if r := w.Write(p, 0o644, strings.NewReader("hi "+d)); r.Error != nil {
			t.Fatal(r.Error)
		}
		eq(t, *w.Read(api.FsReadRequest{Path: p}).Content, "hi "+d)
	}
}

func TestGlobPrunesCachesButKeepsDependencySource(t *testing.T) {
	w := wsWith(t, map[string]string{
		"tmp/.git/a.py": "x", "tmp/__pycache__/b.py": "x", "tmp/node_modules/dep/c.py": "x", "tmp/src/d.py": "x",
	})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "**/*.py", Path: "/workspace/tmp"}).Matches),
		[]string{"/workspace/tmp/node_modules/dep/c.py", "/workspace/tmp/src/d.py"})
}

func TestGlobRequestExcludePrunesDependencyDir(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/node_modules/dep/c.py": "x", "tmp/src/d.py": "x"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "**/*.py", Path: "/workspace/tmp", Exclude: []string{"node_modules"}}).Matches),
		[]string{"/workspace/tmp/src/d.py"})
}

func TestGlobAndGrepPruneEggInfoGlobDefaultAtDepth(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/src/keep.txt": "NEEDLE\n", "tmp/src/mypkg.egg-info/PKG-INFO.txt": "NEEDLE\n"})
	eq(t, paths(w.Glob(api.FsGlobRequest{Pattern: "**/*.txt", Path: "/workspace/tmp"}).Matches), []string{"/workspace/tmp/src/keep.txt"})
	g := w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp"})
	eq(t, len(g.Matches), 1)
}

func TestGrepSingleFileTarget(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/single.txt": "alpha\nNEEDLE here\nomega\n"})
	g := w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp/single.txt"})
	eq(t, fmt.Sprint(g.Matches), fmt.Sprint([]api.FsGrepMatch{{Path: "/workspace/tmp/single.txt", Line: 2, Text: "NEEDLE here"}}))
}

func TestGrepWithGlobFilters(t *testing.T) {
	w := wsWith(t, map[string]string{"tmp/a.py": "NEEDLE\n", "tmp/b.txt": "NEEDLE\n"})
	glob := "*.txt"
	g := w.Grep(api.FsGrepRequest{Pattern: "NEEDLE", Path: "/workspace/tmp", Glob: &glob})
	eq(t, len(g.Matches), 1)
	eq(t, g.Matches[0].Path, "/workspace/tmp/b.txt")
}

func TestLsTraversalAboveTmpIsRejected(t *testing.T) {
	w := newWS(t)
	eq(t, code(w.Ls(api.FsLsRequest{Path: "/workspace/tmp/../../etc"}).Error), "invalid_path")
}

func TestDeleteMissingReportsNotRemoved(t *testing.T) {
	w := newWS(t)
	r := w.Delete(api.FsDeleteRequest{Path: "/workspace/tmp/none"})
	if r.Removed || r.Error != nil {
		t.Fatalf("%+v", r)
	}
}

func TestWriteAndEditLandWithCurrentMtime(t *testing.T) {
	w := newWS(t)
	start := time.Now().Add(-2 * time.Second)
	w.Write("/workspace/tmp/n.txt", 0o644, strings.NewReader("a"))
	info, _ := os.Stat(filepath.Join(w.Root, "tmp/n.txt"))
	if info.ModTime().Before(start) {
		t.Fatal("write mtime not current")
	}
}

func TestReadRawMatchesRead(t *testing.T) {
	w := newWS(t)
	put(t, w, "repo/text.txt", "a\"b\\c\nl2 l3\n\x00z\n")
	put(t, w, "repo/empty.txt", "")
	put(t, w, "repo/bin.dat", "\x00\xff\xfe")
	put(t, w, "repo/short.txt", "one\ntwo\n")
	put(t, w, "repo/big.txt", strings.Repeat("0123456789abcdef\n", 40000))
	reqs := []api.FsReadRequest{
		{Path: "/workspace/repo/text.txt"},
		{Path: "/workspace/repo/empty.txt"},
		{Path: "/workspace/repo/bin.dat"},
		{Path: "/workspace/repo/short.txt", Offset: 9},
		{Path: "/workspace/repo"},
		{Path: "/workspace/repo/missing"},
		{Path: "/workspace/repo/big.txt", Limit: 100000},
	}
	for _, req := range reqs {
		got, body := w.ReadRaw(req)
		if got.Content != nil {
			t.Fatalf("%s: ReadRaw set Content", req.Path)
		}
		if (got.Encoding == nil) != (body == nil) {
			t.Fatalf("%s: encoding %v with body %v", req.Path, got.Encoding, body == nil)
		}
		want := got
		if got.Encoding != nil {
			c := string(body)
			if *got.Encoding == "base64" {
				c = base64.StdEncoding.EncodeToString(body)
			}
			want.Content = &c
		}
		if full := w.Read(req); !reflect.DeepEqual(full, want) {
			t.Fatalf("%s: Read = %+v, ReadRaw = %+v", req.Path, full, want)
		}
	}
	if r, body := w.ReadRaw(reqs[6]); !r.Truncated || !strings.HasSuffix(string(body), readTruncMarker) || len(body) != ReadMaxBytes {
		t.Fatalf("truncated read = %+v, %d bytes", r, len(body))
	}
}

func TestReadPageFastPathMatchesSlow(t *testing.T) {
	numbered := func(n int, sep string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "line %d%s", i, sep)
		}
		return b.String()
	}
	corpus := []struct {
		name     string
		content  string
		wantFast bool
	}{
		{"lf only", numbered(50, "\n"), true},
		{"lf no trailing newline", strings.TrimSuffix(numbered(50, "\n"), "\n"), true},
		{"blank lines", "a\n\n\nb\n\n", true},
		{"single newline", "\n", true},
		{"single line", "abc", true},
		{"utf8 text", "caf\u00e9\n\u4e16\u754c\n\u00c3\n", true},
		{"lead bytes of other characters", "\u00a9 \u201cq\u201d \u2026\n\u00a0", true},
		{"crlf", numbered(20, "\r\n"), false},
		{"lone cr", "a\rb\nc", false},
		{"vt", "a\vb\nc\n", false},
		{"ff", "a\nb\fc\n", false},
		{"fs", "a\x1cb\n", false},
		{"gs", "a\x1db\n", false},
		{"rs", "a\x1eb\n", false},
		{"nel", "a\u0085b\n", false},
		{"line separator", "a\nb\u2028c\nd", false},
		{"paragraph separator", "a\u2029b\n", false},
		{"mixed", "a\nb\vc\r\nd\u2028e\f", false},
		{"separator after the page", numbered(10, "\n") + "x\ry\n", false},
		{"nel last", "a\n\u0085", false},
		{"line separator last", "a\u2028", false},
	}
	offsets := []int{0, 1, 3, 9, 10, 11, 49, 50, 51, 100}
	limits := []int{1, 2, 7, 2000, math.MaxInt}
	for _, c := range corpus {
		t.Run(c.name, func(t *testing.T) {
			fastUsed := false
			for _, offset := range offsets {
				for _, limit := range limits {
					wantContent, wantTotal, wantCount := pageSlow(c.content, offset, limit)
					got, gotTotal, gotCount := readPage([]byte(c.content), offset, limit)
					if gotContent := string(got); gotContent != wantContent || gotTotal != wantTotal || gotCount != wantCount {
						t.Fatalf("offset=%d limit=%d: got (%q, %d, %d), want (%q, %d, %d)",
							offset, limit, gotContent, gotTotal, gotCount, wantContent, wantTotal, wantCount)
					}
					if _, _, _, ok := pageFast([]byte(c.content), offset, limit); ok {
						fastUsed = true
					}
				}
			}
			if fastUsed != c.wantFast {
				t.Fatalf("fast path used = %v, want %v", fastUsed, c.wantFast)
			}
		})
	}
}

func TestGnuWordBoundaries(t *testing.T) {
	for in, want := range map[string]string{
		`\<foo\>`:         `\bfoo\b`,
		`[\<]x`:           `[\<]x`,
		`\\<a`:            `\\<a`,
		`a\>`:             `a\b`,
		`[a\]\<]`:         `[a\]\<]`,
		`[]\<]\<`:         `[]\<]\b`,
		`[^]\>]\>`:        `[^]\>]\b`,
		`[[:alpha:]\<]`:   `[[:alpha:]\<]`,
		`[^[:space:]\>]*`: `[^[:space:]\>]*`,
		`[[:alpha:]]\<x`:  `[[:alpha:]]\bx`,
		`[[.a.]\<]`:       `[[.a.]\<]`,
		`[[=a=]\>]`:       `[[=a=]\>]`,
	} {
		got := gnuWordBoundaries(in)
		eq(t, got, want)
		if _, err := regexp.Compile(in); err == nil {
			if _, err := regexp.Compile(got); err != nil {
				t.Fatalf("%q rewrote to %q which does not compile: %v", in, got, err)
			}
		}
	}
}

func TestGrepWordBoundary(t *testing.T) {
	w := newWS(t)
	put(t, w, "tmp/a.txt", "a cat sat\nconcatenate\n")
	g := w.Grep(api.FsGrepRequest{Pattern: `\<cat\>`, Path: "/workspace/tmp"})
	eq(t, len(g.Matches), 1)
	eq(t, g.Matches[0].Line, 1)
	eq(t, g.Matches[0].Text, "a cat sat")
}
