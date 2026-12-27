package agent

import (
	"bytes"
	"cmp"
	"errors"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srtab/daiv-sandbox/internal/api"
)

func pickAny[T any](rng *rand.Rand, from []T) T { return from[rng.IntN(len(from))] }

func joined(rng *rand.Rand, parts []string, sep string, n int) string {
	out := make([]string, 1+rng.IntN(n))
	for i := range out {
		out[i] = pickAny(rng, parts)
	}
	return strings.Join(out, sep)
}

// linkMembers makes a few links whose targets go down and back up, so that a later link moves an earlier one's target.
func linkMembers(rng *rand.Rand, tb *tarBuilder) (members []string) {
	for range 2 + rng.IntN(3) {
		name := joined(rng, []string{"a", "b"}, "/", 2)
		var target []string
		for range rng.IntN(3) {
			target = append(target, pickAny(rng, []string{"a", "b"}))
		}
		for range rng.IntN(4) {
			target = append(target, "..")
		}
		to := cmp.Or(strings.Join(target, "/"), ".")
		tb.sym(name, to, 0)
		members = append(members, "link "+name+" -> "+to)
	}
	return members
}

// Whatever an archive holds, nothing outside the destination is written, and no link in it leads there.
func TestRandomArchivesStayInside(t *testing.T) {
	t.Parallel()
	names := []string{"a", "b", "c", "..", ".", "repo"}
	for seed := range uint64(4000) {
		rng := rand.New(rand.NewPCG(seed, 0))
		tb := newTar(t)
		var members []string
		if seed%2 == 0 {
			members = linkMembers(rng, tb)
		}
		for range 1 + rng.IntN(7) {
			name := joined(rng, names, "/", 4)
			if rng.IntN(12) == 0 {
				name = "/" + name
			}
			switch rng.IntN(4) {
			case 0:
				tb.dir(name, 0)
				members = append(members, "dir "+name)
			case 1:
				tb.file(name, "written", 0)
				members = append(members, "file "+name)
			default:
				target := joined(rng, names, "/", 5)
				tb.sym(name, target, 0)
				members = append(members, "link "+name+" -> "+target)
			}
		}
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(root, "x", "y", "repo")
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := extractArchive(dest, bytes.NewReader(tb.bytes())); err != nil && !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("seed %d: %v\n%s", seed, err, strings.Join(members, "\n"))
		}
		err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !strings.HasPrefix(dest+"/", p+"/") && !strings.HasPrefix(p, dest+"/") {
				t.Errorf("seed %d wrote %s", seed, strings.TrimPrefix(p, root))
			}
			if e.Type()&fs.ModeSymlink == 0 {
				return nil
			}
			if to, err := filepath.EvalSymlinks(p); err == nil && to != dest && !strings.HasPrefix(to, dest+"/") {
				t.Errorf("seed %d: %s leads to %s", seed, strings.TrimPrefix(p, root), strings.TrimPrefix(to, root))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			t.Fatalf("members:\n%s", strings.Join(members, "\n"))
		}
	}
}

// A rejected archive leaves nothing behind: no file, and no decoder goroutine for goleak to find.
func TestDamagedArchivesLeaveNothing(t *testing.T) {
	t.Parallel()
	noise := make([]byte, 4<<20)
	rng := rand.New(rand.NewPCG(0, 3))
	for i := range noise {
		noise[i] = byte(rng.Uint32())
	}
	good := newTar(t).file("a.txt", "x", 0).file("noise", string(noise), 0).bytes()
	escaping := newTar(t).file("a.txt", "x", 0).file("../b.txt", "x", 0).file("noise", string(noise), 0).bytes()
	archives := map[string][]byte{}
	for format, data := range compressed(t, good) {
		archives[format+", cut short"] = data[:len(data)/2]
		flipped := bytes.Clone(data)
		flipped[len(flipped)/3] ^= 0xff
		archives[format+", one byte wrong"] = flipped
	}
	for format, data := range compressed(t, escaping) {
		archives[format+", escaping"] = data
	}
	for name, data := range archives {
		dest := t.TempDir()
		_, err := extractArchive(dest, bytes.NewReader(data))
		if err != nil && !errors.Is(err, ErrInvalidArchive) {
			t.Errorf("%s: %v", name, err)
		}
		if err == nil && !strings.HasSuffix(name, "one byte wrong") {
			t.Errorf("%s: accepted", name)
		}
		if left, _ := os.ReadDir(dest); err != nil && len(left) > 0 {
			t.Errorf("%s: rejected, but %d entries stay", name, len(left))
		}
	}
}

func lineNumber(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func class(rng *rand.Rand) string {
	items := []string{"a", "b", "o", "_", "<", "a-f", ".", ":", "=", "[:alpha:]", "[:digit:]", "[:space:]", `\<`, `\>`}
	open := pickAny(rng, []string{"[", "[^"})
	if rng.IntN(4) == 0 {
		open += "]"
	}
	return open + joined(rng, items, "", 3) + "]"
}

// Patterns grep -E and RE2 both accept must match the same lines: callers write grep's syntax.
func TestRandomPatternsMatchAsGNUGrep(t *testing.T) {
	t.Parallel()
	grep, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("no grep")
	}
	if v, err := exec.Command(grep, "--version").Output(); err != nil || !bytes.Contains(v, []byte("GNU grep")) {
		t.Skip("not GNU grep")
	}
	tokens := []string{
		// 1.0 reads \< and \> as \b, so they stand only where the two agree.
		"a", "b", "foo", "_", "-", " ", ".", "1", `\<foo`, `\<[[:alpha:]]`, `foo\>`, `[ab]\>`, `\b`, `\w`, `\W`, `\s`, `\.`, "^", "$", "|", "(a|b)", "(foo)", "a*", "b+", "o?",
		"[ab]", "[^a]", "[]a]", "[^]a]", "[a-f]", "[[:alpha:]]", "[[:digit:]_]", "[^[:space:]]", "[[:alpha:]<]", "a{2}",
		"[.]", "[=a]", "[.b]", "[a:]", "[<:]", `[]:]\<foo`,
	}
	// No line holds a backslash: in a bracket expression GNU grep reads one as itself, RE2 as an escape.
	lines := []string{"foo", "foo bar", "a_b", "aab", "a-b", "]", "a]b", "<a>", "x foo.", "_foo_", "1 2", "", " ", "foobar", "barfoo", "b1", "<", "[a]"}
	ws := &Workspace{Root: t.TempDir(), Prune: DefaultPrune}
	file := filepath.Join(ws.Root, "f.txt")
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	compared := 0
	for seed := range uint64(1500) {
		rng := rand.New(rand.NewPCG(seed, 1))
		pattern := joined(rng, append([]string{class(rng), class(rng), class(rng)}, tokens...), "", 5)
		if quantified := regexp.MustCompile(`(^|[|(^])[*+?{]|[*+?}][*+?{]|[$^][*+?{]|\\[<>b][*+?{]`); quantified.MatchString(pattern) {
			continue
		}
		cmd := exec.Command(grep, "-nE", "--", pattern, file)
		cmd.Env = []string{"LC_ALL=C.UTF-8"}
		out, err := cmd.Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 2 {
			continue
		}
		var want, got []int
		for _, l := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
			if n, _, ok := strings.Cut(l, ":"); ok {
				want = append(want, lineNumber(t, n))
			}
		}
		resp := ws.Grep(api.FsGrepRequest{Path: "/workspace", Pattern: pattern})
		if resp.Error != nil {
			t.Errorf("%q: grep -E takes it, fs/grep answers %+v", pattern, resp.Error)
			continue
		}
		for _, m := range resp.Matches {
			got = append(got, m.Line)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q matches lines %v, grep -E matches %v", pattern, got, want)
		}
		compared++
	}
	if compared < 500 {
		t.Fatalf("only %d patterns compared", compared)
	}
}
