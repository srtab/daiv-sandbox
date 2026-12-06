package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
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
	eq(t, code(g.Error), "exec_failed")
	eq(t, len(g.Matches), 0)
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
