package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

type tarBuilder struct {
	t  *testing.T
	tw *tar.Writer
	b  *bytes.Buffer
}

func newTar(t *testing.T) *tarBuilder {
	b := &bytes.Buffer{}
	return &tarBuilder{t: t, tw: tar.NewWriter(b), b: b}
}

func (tb *tarBuilder) hdr(h *tar.Header) {
	tb.t.Helper()
	if err := tb.tw.WriteHeader(h); err != nil {
		tb.t.Fatal(err)
	}
}

func (tb *tarBuilder) file(name, content string, mtime int64) *tarBuilder {
	tb.hdr(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(mtime, 0)})
	if _, err := tb.tw.Write([]byte(content)); err != nil {
		tb.t.Fatal(err)
	}
	return tb
}

func (tb *tarBuilder) fileMode(name string, mode int64) *tarBuilder {
	tb.hdr(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: 1, ModTime: time.Unix(1_600_000_000, 0)})
	_, _ = tb.tw.Write([]byte("x"))
	return tb
}

func (tb *tarBuilder) dir(name string, mtime int64) *tarBuilder {
	tb.hdr(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Unix(mtime, 0)})
	return tb
}

func (tb *tarBuilder) dirMode(name string, mode int64) *tarBuilder {
	tb.hdr(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: mode, ModTime: time.Unix(1_600_000_000, 0)})
	return tb
}

func (tb *tarBuilder) sym(name, target string, mtime int64) *tarBuilder {
	tb.hdr(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777, ModTime: time.Unix(mtime, 0)})
	return tb
}

func (tb *tarBuilder) special(name string, typ byte, link string) *tarBuilder {
	tb.hdr(&tar.Header{Name: name, Typeflag: typ, Linkname: link, Mode: 0o644, ModTime: time.Unix(1_600_000_000, 0)})
	return tb
}

func (tb *tarBuilder) bytes() []byte {
	tb.t.Helper()
	if err := tb.tw.Close(); err != nil {
		tb.t.Fatal(err)
	}
	return tb.b.Bytes()
}

func runSeed(t *testing.T, data []byte) (dir string, skipped skipReport, err error) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "repo")
	skipped, err = extractArchive(dir, bytes.NewReader(data))
	return dir, skipped, err
}

func mustSeed(t *testing.T, tb *tarBuilder) (string, skipReport) {
	t.Helper()
	dir, skipped, err := runSeed(t, tb.bytes())
	if err != nil {
		t.Fatal(err)
	}
	return dir, skipped
}

func lstat(t *testing.T, dir, name string) os.FileInfo {
	t.Helper()
	fi, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("expected %s to exist: %v", name, err)
	}
	return fi
}

func absent(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
		t.Errorf("expected %s to be absent", name)
	}
}

func TestSanitizeArchiveStream(t *testing.T) {
	t.Run("keeps_member_mtimes", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).
			dir("pkg", 1_600_000_000).
			file("pkg/mod.py", "x", 1_600_000_001).
			sym("pkg/link.py", "mod.py", 1_600_000_002))
		for name, want := range map[string]int64{"pkg": 1_600_000_000, "pkg/mod.py": 1_600_000_001, "pkg/link.py": 1_600_000_002} {
			if got := lstat(t, dir, name).ModTime().Unix(); got != want {
				t.Errorf("%s mtime = %d, want %d", name, got, want)
			}
		}
		if skipped.Count != 0 {
			t.Errorf("skipped = %v", skipped)
		}
	})

	t.Run("dates_undated_and_synthesized_members_now", func(t *testing.T) {
		tb := newTar(t).dir("explicit", 0).file("synth/sub/mod.py", "x", 0).sym("synth/link.py", "sub/mod.py", 0)
		before := time.Now().Unix()
		dir, skipped := mustSeed(t, tb)
		after := time.Now().Unix()
		for _, name := range []string{"explicit", "synth", "synth/sub", "synth/sub/mod.py", "synth/link.py"} {
			if got := lstat(t, dir, name).ModTime().Unix(); got < before || got > after {
				t.Errorf("%s mtime = %d, want within [%d, %d]", name, got, before, after)
			}
		}
		if skipped.Count != 0 {
			t.Errorf("skipped = %v", skipped)
		}
	})

	t.Run("preserves_in_tree_symlinks", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).
			file("docs/file.txt", "hello", 0).
			sym("docs/link.txt", "file.txt", 0).
			sym("top-link.txt", "docs/../docs/file.txt", 0).
			sym("a/b/link.txt", "../../docs/file.txt", 0))
		for name, want := range map[string]string{
			"docs/link.txt": "file.txt", "top-link.txt": "docs/../docs/file.txt", "a/b/link.txt": "../../docs/file.txt",
		} {
			got, err := os.Readlink(filepath.Join(dir, name))
			if err != nil || got != want {
				t.Errorf("%s -> %q (%v), want %q", name, got, err, want)
			}
		}
		if b, err := os.ReadFile(filepath.Join(dir, "a/b/link.txt")); err != nil || string(b) != "hello" {
			t.Errorf("symlink does not resolve: %q %v", b, err)
		}
		if skipped.Count != 0 {
			t.Errorf("skipped = %v", skipped)
		}
	})

	t.Run("skips_escaping_symlinks", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).
			file("file.txt", "x", 0).
			sym("abs-link", "/etc/passwd", 0).
			sym("up-link", "../outside", 0).
			sym("sneaky-link", "a/../../outside", 0).
			sym("dotdot-link", "..", 0).
			sym("a/nested-up", "../../outside", 0).
			sym("empty-link", "", 0))
		lstat(t, dir, "file.txt")
		for _, n := range []string{"abs-link", "up-link", "sneaky-link", "dotdot-link", "a/nested-up", "empty-link"} {
			absent(t, dir, n)
		}
		if skipped.Count != 6 {
			t.Errorf("skipped = %v, want 6", skipped)
		}
	})

	t.Run("skips_chained_symlink_escape", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).dir("a", 0).sym("a/b", "..", 0).sym("c", "a/b/../z", 0))
		lstat(t, dir, "a/b")
		absent(t, dir, "c")
		if skipped.Count != 1 {
			t.Errorf("skipped = %v, want 1", skipped)
		}
	})

	t.Run("skips_members_under_symlinked_dirs", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).
			dir("real", 0).
			sym("alias", "real", 0).
			file("alias/file.txt", "pwned", 0).
			dir("a", 0).
			sym("a/alias", "real", 0).
			file("a/alias/b/deep.txt", "pwned", 0))
		lstat(t, dir, "alias")
		lstat(t, dir, "a/alias")
		absent(t, dir, "real/file.txt")
		absent(t, dir, "real/b")
		if skipped.Count != 2 {
			t.Errorf("skipped = %v, want 2", skipped)
		}
	})

	t.Run("skips_symlink_colliding_with_earlier_dir", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).file("alias/file.txt", "x", 0).sym("alias", "real", 0))
		if !lstat(t, dir, "alias").IsDir() {
			t.Error("alias should stay a directory")
		}
		lstat(t, dir, "alias/file.txt")
		if skipped.Count != 1 {
			t.Errorf("skipped = %v, want 1", skipped)
		}
	})

	t.Run("skips_file_colliding_with_earlier_symlink", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).
			dir("real", 0).
			sym("alias", "real", 0).
			file("alias", "x", 0).
			sym("alias", "elsewhere", 0))
		if got, _ := os.Readlink(filepath.Join(dir, "alias")); got != "real" {
			t.Errorf("alias -> %q, want real", got)
		}
		if skipped.Count != 2 {
			t.Errorf("skipped = %v, want 2", skipped)
		}
	})

	t.Run("synthesizes_parents_for_symlinks", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).sym("pkg/link", "target", 0))
		if !lstat(t, dir, "pkg").IsDir() {
			t.Error("pkg should be a directory")
		}
		if lstat(t, dir, "pkg/link").Mode()&os.ModeSymlink == 0 {
			t.Error("pkg/link should be a symlink")
		}
		if skipped.Count != 0 {
			t.Errorf("skipped = %v", skipped)
		}
	})

	t.Run("logs_one_skip_summary", func(t *testing.T) {
		_, skipped := mustSeed(t, newTar(t).file("file.txt", "x", 0).sym("abs-link", "/etc/passwd", 0).sym("up-link", "../outside", 0))
		got := skipped.Summary()
		if skipped.Count != 2 || !strings.Contains(got, "dropped 2 of 3 members") ||
			!strings.Contains(got, `"abs-link"`) || !strings.Contains(got, `"up-link"`) {
			t.Errorf("summary = %q", got)
		}
	})

	t.Run("summary_bounds_reported_names", func(t *testing.T) {
		tb := newTar(t)
		for i := 0; i < 25; i++ {
			tb.sym(fmt.Sprintf("l%d", i), "/abs", 0)
		}
		_, skipped := mustSeed(t, tb)
		if skipped.Count != 25 || len(skipped.Names) != 20 || !strings.HasSuffix(skipped.Summary(), ", …") {
			t.Errorf("count=%d names=%d", skipped.Count, len(skipped.Names))
		}
	})

	t.Run("keeps_contiguous_file_members", func(t *testing.T) {
		tb := newTar(t)
		tb.hdr(&tar.Header{Name: "cont", Typeflag: tar.TypeCont, Mode: 0o644, Size: 1, ModTime: time.Unix(1_600_000_000, 0)})
		_, _ = tb.tw.Write([]byte("x"))
		dir, skipped := mustSeed(t, tb)
		lstat(t, dir, "cont")
		if skipped.Count != 0 {
			t.Errorf("skipped = %v", skipped)
		}
	})

	t.Run("skips_hardlinks", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).file("file.txt", "hello", 0).special("hardlink.txt", tar.TypeLink, "file.txt"))
		lstat(t, dir, "file.txt")
		absent(t, dir, "hardlink.txt")
		if skipped.Count != 1 {
			t.Errorf("skipped = %v, want 1", skipped)
		}
	})

	t.Run("skips_devices_and_fifos", func(t *testing.T) {
		dir, skipped := mustSeed(t, newTar(t).
			special("null", tar.TypeChar, "").
			special("blk", tar.TypeBlock, "").
			special("pipe", tar.TypeFifo, "").
			file("ok", "x", 0))
		for _, n := range []string{"null", "blk", "pipe"} {
			absent(t, dir, n)
		}
		lstat(t, dir, "ok")
		if skipped.Count != 3 {
			t.Errorf("skipped = %v, want 3", skipped)
		}
	})

	t.Run("synthesizes_missing_parent_dirs", func(t *testing.T) {
		dir, _ := mustSeed(t, newTar(t).file("pkg/sub/mod.py", "x=1\n", 0))
		for _, d := range []string{"pkg", "pkg/sub"} {
			fi := lstat(t, dir, d)
			if !fi.IsDir() || fi.Mode().Perm() != 0o755 {
				t.Errorf("%s: dir=%v mode=%o, want dir 755", d, fi.IsDir(), fi.Mode().Perm())
			}
		}
	})

	t.Run("preserves_explicit_dir_entry_once", func(t *testing.T) {
		dir, _ := mustSeed(t, newTar(t).dirMode("pkg", 0o775).fileMode("pkg/mod.py", 0o644))
		if got := lstat(t, dir, "pkg").Mode().Perm(); got != 0o775 {
			t.Errorf("pkg mode = %o, want 775", got)
		}
	})

	t.Run("raises_on_empty_stream", func(t *testing.T) {
		_, _, err := runSeed(t, nil)
		if !errors.Is(err, ErrInvalidArchive) || !strings.Contains(err.Error(), "Invalid or truncated archive") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("raises_on_garbage_bytes", func(t *testing.T) {
		_, _, err := runSeed(t, []byte("this is definitely not a tar archive!!!!!"))
		if !errors.Is(err, ErrInvalidArchive) || !strings.Contains(err.Error(), "Invalid or truncated archive") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("raises_on_absolute_path_member", func(t *testing.T) {
		_, _, err := runSeed(t, newTar(t).file("/etc/passwd", "hello", 0).bytes())
		if !errors.Is(err, ErrInvalidArchive) || !strings.Contains(err.Error(), "absolute path") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("raises_on_traversal_member", func(t *testing.T) {
		_, _, err := runSeed(t, newTar(t).file("../evil.py", "hello", 0).bytes())
		if !errors.Is(err, ErrInvalidArchive) || !strings.Contains(err.Error(), "traversal") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("raises_on_truncated_archive", func(t *testing.T) {
		data := newTar(t).file("big", strings.Repeat("x", 5000), 0).bytes()
		_, _, err := runSeed(t, data[:1500])
		if !errors.Is(err, ErrInvalidArchive) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestSeedModes(t *testing.T) {
	dir, _ := mustSeed(t, newTar(t).
		fileMode("setuid", 0o4755).
		fileMode("ro", 0o400).
		fileMode("exec", 0o750).
		fileMode("plain", 0o600).
		dirMode("sticky", 0o1700))
	want := map[string]os.FileMode{"setuid": 0o755, "ro": 0o644, "exec": 0o755, "plain": 0o644, "sticky": 0o755}
	for name, mode := range want {
		fi := lstat(t, dir, name)
		if fi.Mode() != mode && fi.Mode() != mode|os.ModeDir {
			t.Errorf("%s mode = %v, want %o", name, fi.Mode(), mode)
		}
	}
}

func TestSeedDirMtimeSetAfterContents(t *testing.T) {
	dir, _ := mustSeed(t, newTar(t).dir("d", 1_500_000_000).file("d/f", "x", 1_600_000_000))
	if got := lstat(t, dir, "d").ModTime().Unix(); got != 1_500_000_000 {
		t.Errorf("dir mtime = %d", got)
	}
}

func TestSeedNeverWritesOutsideDestination(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(root, "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := newTar(t).dir("d", 0).sym("d/up", "..", 0).file("d/up/../../outside/pwn", "x", 0).file("d/up/x", "y", 0).bytes()
	if _, err := extractArchive(dest, bytes.NewReader(data)); err != nil {
		if !errors.Is(err, ErrInvalidArchive) {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "outside", "pwn")); err == nil {
		t.Error("write escaped the destination")
	}
	if _, err := os.Lstat(filepath.Join(root, "x")); err == nil {
		t.Error("write through symlink escaped the destination")
	}
}

func TestSeedDropsSymlinkRedirectedOutsideByLaterSymlink(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "repo")
	if err := os.WriteFile(filepath.Join(root, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := newTar(t).dir("b", 0).sym("a", "b/c/../secret", 0).sym("b/c", "..", 0).sym("ok", "b", 0).bytes()
	skipped, err := extractArchive(dest, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	absent(t, dest, "a")
	lstat(t, dest, "b/c")
	lstat(t, dest, "ok")
	if skipped.Count != 1 || skipped.Total != 4 || len(skipped.Names) != 1 || skipped.Names[0] != "a" {
		t.Errorf("skipped = %+v, want only a", skipped)
	}
}

func TestSeedClearsDestination(t *testing.T) {
	ws := &Workspace{Root: t.TempDir()}
	dest := filepath.Join(ws.Root, "repo")
	if err := os.MkdirAll(filepath.Join(dest, ".hidden", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"old.txt", ".dot", ".hidden/sub/x", "..odd"} {
		if err := os.WriteFile(filepath.Join(dest, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Seed(ws, "repo", bytes.NewReader(newTar(t).file("new.txt", "n", 0).bytes())); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dest)
	if len(entries) != 1 || entries[0].Name() != "new.txt" {
		t.Errorf("entries = %v", entries)
	}
}

func TestSeedKindMapping(t *testing.T) {
	ws := &Workspace{Root: t.TempDir()}
	for _, kind := range []string{"repo", "skills", "repos"} {
		if err := Seed(ws, kind, bytes.NewReader(newTar(t).file(kind+".txt", "n", 0).bytes())); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(ws.Root, kind, kind+".txt")); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if err := Seed(ws, "bogus", bytes.NewReader(nil)); err == nil {
		t.Error("unknown kind should fail")
	}
}

func TestSeedRejectedArchiveLeavesDestinationEmpty(t *testing.T) {
	ws := &Workspace{Root: t.TempDir()}
	bad := newTar(t).dir("d", 0).file("d/partial.txt", "x", 0).file("../evil", "x", 0).bytes()
	if err := Seed(ws, "repo", bytes.NewReader(bad)); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("err = %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(ws.Root, "repo"))
	if err != nil || len(entries) != 0 {
		t.Errorf("entries = %v, err = %v", entries, err)
	}
}

func TestSeedFailedArchiveThenRetryExtractsCleanly(t *testing.T) {
	ws := &Workspace{Root: t.TempDir()}
	bad := newTar(t).file("partial.txt", "x", 0).file("../evil", "x", 0).bytes()
	if err := Seed(ws, "repo", bytes.NewReader(bad)); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("err = %v", err)
	}
	if err := Seed(ws, "repo", bytes.NewReader(newTar(t).file("good.txt", "x", 0).bytes())); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(ws.Root, "repo"))
	if len(entries) != 1 || entries[0].Name() != "good.txt" {
		t.Errorf("entries = %v", entries)
	}
}

// compressed returns data in every format a seed takes, bar bzip2, which Go cannot write.
func compressed(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{"plain": data}
	for name, open := range map[string]func(io.Writer) (io.WriteCloser, error){
		"gzip": func(w io.Writer) (io.WriteCloser, error) { return gzip.NewWriter(w), nil },
		"zstd": func(w io.Writer) (io.WriteCloser, error) { return zstd.NewWriter(w) },
		"xz":   func(w io.Writer) (io.WriteCloser, error) { return xz.NewWriter(w) },
	} {
		var b bytes.Buffer
		w, err := open(&b)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		out[name] = b.Bytes()
	}
	return out
}

func TestSeedCompression(t *testing.T) {
	cases := compressed(t, newTar(t).file("a/b.txt", "payload", 1_600_000_000).bytes())
	bz, err := base64.StdEncoding.DecodeString(bzip2Fixture)
	if err != nil {
		t.Fatal(err)
	}
	cases["bzip2"] = bz
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			dir, _, err := runSeed(t, data)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(dir, "a/b.txt"))
			if err != nil || string(b) != "payload" {
				t.Errorf("content = %q, %v", b, err)
			}
		})
	}
}

func TestSeedMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	if IsSeeded(dir) {
		t.Fatal("fresh dir should not be seeded")
	}
	if err := MarkSeeded(dir); err != nil {
		t.Fatal(err)
	}
	if !IsSeeded(dir) {
		t.Fatal("marker not seen")
	}
	if _, err := os.Stat(filepath.Join(dir, "seeded")); err != nil {
		t.Fatal(err)
	}
}

const bzip2Fixture = "QlpoOTFBWSZTWSP2SHoAAHF7gMkAAAhAAf+AACB0BN5gCAggAFQ0ptTJoBkbUDTyCSSeoA0AaAH3VZBCDZ0hEzCEYc41D50QQIZMSle4nYEJoYB4uiHm5Lr5QRIvHPlPe5L8xqzK2cNiIgLC7kinChIEfskPQA=="
