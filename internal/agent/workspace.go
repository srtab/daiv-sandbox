package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const (
	LogicalRoot      = "/workspace"
	ReadMaxBytes     = 512_000
	readDefaultLimit = 2000
	grepMatchCap     = 200
	// At 2000, a full reply fits wire.MaxMsgBytes (JSON: up to 6 bytes a character), and DAIV leaves the lines
	// alone: it cuts longer ones around the literal pattern. The window leaves room for the clip notes.
	grepLineMax    = 2000
	grepLineWindow = grepLineMax - 100
)

var DefaultPrune = []string{
	".git", ".hg", ".svn", ".idea", ".vs", "__pycache__", ".ruff_cache", ".mypy_cache", ".pytest_cache",
	".pyre", ".pytype", ".hypothesis", ".ipynb_checkpoints", "*.egg-info", ".eggs", ".next", ".nuxt",
	".svelte-kit", ".turbo", ".parcel-cache", ".angular", ".vite", ".astro", ".docusaurus", ".cache",
	".phpunit.cache", ".gradle", "target", "obj",
}

type Workspace struct {
	Root  string
	Prune []string
}

func fsErr(code api.FsErrorCode, format string, args ...any) *api.FsError {
	return &api.FsError{Code: code, Message: fmt.Sprintf(format, args...)}
}

func pyRepr(s string) string {
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = `"`
	}
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\x00", `\x00`)
	out := r.Replace(s)
	if quote == "'" {
		out = strings.ReplaceAll(out, "'", `\'`)
	}
	return quote + out + quote
}

func validatePath(p string, allowRoot bool) (string, error) {
	if strings.ContainsAny(p, "\x00\n\r") {
		return "", fmt.Errorf("path must not contain NUL or newline characters: %s", pyRepr(p))
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path must be absolute, got: %s", pyRepr(p))
	}
	var parts []string
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "", ".":
		case "..":
			return "", fmt.Errorf("path must not contain '..' segments: %s", pyRepr(p))
		default:
			parts = append(parts, seg)
		}
	}
	canonical := "/" + strings.Join(parts, "/")
	if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
		canonical = "/" + canonical
	}
	if canonical == LogicalRoot {
		if allowRoot {
			return canonical, nil
		}
		return "", fmt.Errorf("path must not equal a reserved root: %s", pyRepr(p))
	}
	if strings.HasPrefix(canonical, LogicalRoot+"/") {
		return canonical, nil
	}
	return "", fmt.Errorf("path must be under one of ('%s',), got: %s", LogicalRoot, pyRepr(p))
}

func (w *Workspace) resolve(p string, allowRoot bool) (canonical, real string, ferr *api.FsError) {
	canonical, err := validatePath(p, allowRoot)
	if err != nil {
		return "", "", &api.FsError{Code: api.FsInvalidPath, Message: err.Error()}
	}
	return canonical, filepath.Join(w.Root, strings.TrimPrefix(canonical, LogicalRoot)), nil
}

func notExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func sanitize(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func joinLogical(base, rel string) string {
	return path.Join(base, rel)
}

func (w *Workspace) pruneMatchers(extra []string) []*regexp.Regexp {
	names := append(append([]string{}, w.Prune...), extra...)
	out := make([]*regexp.Regexp, 0, len(names))
	for _, n := range names {
		out = append(out, fnmatchRegexp(n))
	}
	return out
}

func anyMatch(res []*regexp.Regexp, name string) bool {
	for _, re := range res {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

type skippedPaths struct {
	count int
	first string
}

func (s *skippedPaths) add(path string) {
	if s.count == 0 {
		s.first = path
	}
	s.count++
}

func (s skippedPaths) warning(kind string) string {
	return fmt.Sprintf("skipped %d %s that could not be read, such as %s", s.count, kind, sanitize(s.first))
}

func skippedError(files, dirs skippedPaths, matches int, kind string) *api.FsError {
	var parts []string
	if files.count > 0 {
		parts = append(parts, files.warning("file(s)"))
	}
	if dirs.count == 1 {
		parts = append(parts, dirs.warning("directory"))
	} else if dirs.count > 1 {
		parts = append(parts, dirs.warning("directories"))
	}
	if len(parts) == 0 {
		return nil
	}
	if matches == 0 {
		parts = append(parts, "no other "+kind+" matches")
	}
	return fsErr(api.FsExecFailed, "%s", strings.Join(parts, "; "))
}

func (w *Workspace) walk(canonical, real string, prune []*regexp.Regexp, fn func(rel string, d fs.DirEntry) error) skippedPaths {
	var skipped skippedPaths
	// Without the trailing slash, WalkDir does not descend into a root that is itself a symlink.
	_ = filepath.WalkDir(real+"/", func(p string, d fs.DirEntry, err error) error { //nolint:gocritic // walk itself
		rel, relErr := filepath.Rel(real, p)
		if relErr != nil {
			return nil //nolint:nilerr // p is always below real
		}
		rel = filepath.ToSlash(rel)
		switch {
		case notExist(err):
			return fs.SkipDir
		case err != nil:
			skipped.add(joinLogical(canonical, rel))
			return fs.SkipDir
		case rel == ".":
			return nil
		case d.IsDir() && anyMatch(prune, d.Name()):
			return fs.SkipDir
		}
		return fn(rel, d)
	})
	return skipped
}

func realJoin(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}

func baseName(logical string) string {
	return logical[strings.LastIndex(logical, "/")+1:]
}
