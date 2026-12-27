package agent

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srtab/daiv-sandbox/internal/api"
)

type treeNode struct {
	rel         string
	dir, locked bool
	needle      bool
	symlink     bool
}

// randomTree writes a tree below root and returns what it holds; locked ones cannot be read.
func randomTree(t *testing.T, rng *rand.Rand, root string) (nodes []treeNode) {
	t.Helper()
	var fill func(dir string, depth int)
	fill = func(dir string, depth int) {
		for i := range 1 + rng.IntN(4) {
			n := treeNode{rel: path.Join(dir, fmt.Sprintf("%s%d%s", pickAny(rng, []string{"a", "skip"}), i, pickAny(rng, []string{"", ".py", ".txt"})))}
			real := filepath.Join(root, n.rel)
			kind := rng.IntN(6)
			switch {
			case kind < 2 && depth < 3:
				n.dir = true
				if err := os.Mkdir(real, 0o755); err != nil {
					t.Fatal(err)
				}
				fill(n.rel, depth+1)
			case kind == 2:
				n.symlink = true
				if err := os.Symlink(pickAny(rng, []string{".", "missing", "/"}), real); err != nil {
					t.Fatal(err)
				}
			default:
				n.needle = rng.IntN(2) == 0
				content := "x\n"
				if n.needle {
					content = "x\nNEEDLE\n"
				}
				if err := os.WriteFile(real, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if n.locked = !n.symlink && rng.IntN(5) == 0; n.locked {
				if err := os.Chmod(real, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(real, 0o755) })
			}
			nodes = append(nodes, n)
		}
	}
	fill("", 0)
	return nodes
}

var skippedCount = regexp.MustCompile(`skipped (\d+) `)

func skippedIn(t *testing.T, e *api.FsError) (n int) {
	t.Helper()
	if e == nil {
		return 0
	}
	for _, m := range skippedCount.FindAllStringSubmatch(e.Message, -1) {
		c, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}
		n += c
	}
	if n == 0 {
		t.Errorf("unexpected error %+v", e)
	}
	return n
}

// Searches find every match they can read, say how much they could not, and count nothing they were not asked for.
func TestRandomTreesAreSearchedWhole(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	globs := map[string]func(name string) bool{
		"*":    func(string) bool { return true },
		"*.py": func(name string) bool { return strings.HasSuffix(name, ".py") },
		"a*":   func(name string) bool { return strings.HasPrefix(name, "a") },
	}
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 2))
		w := newWS(t)
		root := filepath.Join(w.Root, "tmp", "tree")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("tree", filepath.Join(w.Root, "tmp", "link")); err != nil {
			t.Fatal(err)
		}
		nodes := randomTree(t, rng, root)
		var exclude []string
		excluded := func(name string) bool { return len(exclude) > 0 && strings.HasPrefix(name, "skip") }
		if rng.IntN(2) == 0 {
			exclude = []string{"skip*"}
		}
		hidden := func(rel string) bool {
			return slices.ContainsFunc(nodes, func(n treeNode) bool {
				return n.dir && (n.locked || excluded(path.Base(n.rel))) && strings.HasPrefix(rel, n.rel+"/")
			})
		}
		base := "/workspace/tmp/" + pickAny(rng, []string{"tree", "link"})
		for glob, matches := range globs {
			var globbed, grepped []string
			globSkips, grepSkips := 0, 0
			for _, n := range nodes {
				name := path.Base(n.rel)
				if hidden(n.rel) || n.dir && excluded(name) {
					continue
				}
				if matches(name) {
					globbed = append(globbed, base+"/"+n.rel)
				}
				switch {
				case n.dir && n.locked:
					globSkips++
					grepSkips++
				case n.dir || n.symlink || !matches(name):
				case n.locked:
					grepSkips++
				case n.needle:
					grepped = append(grepped, base+"/"+n.rel)
				}
			}
			slices.Sort(globbed)
			slices.Sort(grepped)
			var got []string
			gl := w.Glob(api.FsGlobRequest{Path: base, Pattern: "**/" + glob, Exclude: exclude})
			for _, m := range gl.Matches {
				got = append(got, m.Path)
			}
			if skips := skippedIn(t, gl.Error); !slices.Equal(got, globbed) || skips != globSkips {
				t.Errorf("seed %d: glob **/%s in %s = %q, %d skipped; want %q, %d skipped", seed, glob, base, got, skips, globbed, globSkips)
			}
			got = nil
			gr := w.Grep(api.FsGrepRequest{Path: base, Pattern: "NEEDLE", Glob: &glob, Exclude: exclude})
			for _, m := range gr.Matches {
				got = append(got, m.Path)
			}
			slices.Sort(got)
			if skips := skippedIn(t, gr.Error); !slices.Equal(got, grepped) || skips != grepSkips {
				t.Errorf("seed %d: grep in %s of %s = %q, %d skipped; want %q, %d skipped", seed, base, glob, got, skips, grepped, grepSkips)
			}
		}
		if t.Failed() {
			t.Fatalf("exclude %q, tree %+v", exclude, nodes)
		}
	}
}
