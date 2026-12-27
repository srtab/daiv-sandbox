package agent

import (
	"errors"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/srtab/daiv-sandbox/internal/api"
)

func (w *Workspace) Ls(req api.FsLsRequest) api.FsLsResponse {
	resp := api.FsLsResponse{Entries: []api.FsEntry{}}
	canonical, real, ferr := w.resolve(req.Path, true)
	if ferr != nil {
		resp.Error = ferr
		return resp
	}
	info, err := os.Stat(real)
	switch {
	case notExist(err):
		resp.Error = fsErr(api.FsNotFound, "No such directory: %s", req.Path)
		return resp
	case errors.Is(err, fs.ErrPermission):
		resp.Error = fsErr(api.FsPermissionDenied, "Permission denied: %s", req.Path)
		return resp
	case err != nil:
		resp.Error = fsErr(api.FsExecFailed, "ls failed for %s: %v", req.Path, err)
		return resp
	case !info.IsDir():
		resp.Error = fsErr(api.FsNotADirectory, "Not a directory: %s", req.Path)
		return resp
	}
	des, err := os.ReadDir(real)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			resp.Error = fsErr(api.FsPermissionDenied, "Permission denied: %s", req.Path)
		} else {
			resp.Error = fsErr(api.FsExecFailed, "ls failed for %s: %v", req.Path, err)
		}
		return resp
	}
	for _, d := range des {
		resp.Entries = append(resp.Entries, api.FsEntry{Path: sanitize(joinLogical(canonical, d.Name())), IsDir: d.IsDir()})
	}
	return resp
}

func (w *Workspace) Glob(req api.FsGlobRequest) api.FsGlobResponse {
	resp := api.FsGlobResponse{Matches: []api.FsEntry{}}
	canonical, real, ferr := w.resolve(req.Path, true)
	if ferr != nil {
		resp.Error = ferr
		return resp
	}
	re, err := globRegexp(req.Pattern)
	if err != nil {
		resp.Error = fsErr(api.FsInvalidPattern, "invalid glob pattern: %s", pyRepr(req.Pattern))
		return resp
	}
	info, err := os.Stat(real)
	switch {
	case notExist(err):
		resp.Error = fsErr(api.FsNotFound, "No such directory: %s", req.Path)
		return resp
	case errors.Is(err, fs.ErrPermission):
		resp.Error = fsErr(api.FsPermissionDenied, "Permission denied: %s", req.Path)
		return resp
	case err != nil:
		resp.Error = fsErr(api.FsExecFailed, "find failed for %s: %v", req.Path, err)
		return resp
	case !info.IsDir():
		resp.Error = fsErr(api.FsNotADirectory, "Not a directory: %s", req.Path)
		return resp
	}
	if f, err := os.Open(real); err != nil {
		resp.Error = fsErr(api.FsPermissionDenied, "Permission denied: %s", req.Path)
		return resp
	} else {
		f.Close()
	}
	dirs := newGlobDirs(req.Pattern)
	skipped := w.walk(canonical, real, w.pruneMatchers(req.Exclude), func(rel string, d fs.DirEntry) error {
		if re.MatchString(rel) {
			resp.Matches = append(resp.Matches, api.FsEntry{Path: sanitize(joinLogical(canonical, rel)), IsDir: d.IsDir()})
		}
		if d.IsDir() && !dirs.mayContain(rel) {
			return fs.SkipDir
		}
		return nil
	})
	sort.Slice(resp.Matches, func(i, j int) bool { return resp.Matches[i].Path < resp.Matches[j].Path })
	if skipped.count > 0 {
		resp.Error = fsErr(api.FsExecFailed, "%s", skipped.dirWarning())
		if len(resp.Matches) == 0 {
			resp.Error.Message += "; no other path matches"
		}
	}
	return resp
}

type globDirs struct {
	prefix []*regexp.Regexp
	deep   bool
}

func newGlobDirs(pattern string) globDirs {
	var g globDirs
	parts := strings.Split(pattern, "/")
	for i, part := range parts {
		// A class can match "/" itself ("[!x]"), so past one the parts no longer line up with directories.
		if part == "**" || strings.Contains(part, "[") {
			g.deep = true
			break
		}
		if i < len(parts)-1 {
			g.prefix = append(g.prefix, fnmatchRegexp(part))
		}
	}
	return g
}

func (g globDirs) mayContain(dir string) bool {
	for i, name := range strings.Split(dir, "/") {
		if i == len(g.prefix) {
			return g.deep
		}
		if !g.prefix[i].MatchString(name) {
			return false
		}
	}
	return true
}

const classAny = `[^\x00-\x{10FFFF}]`

func translateSegment(pat string) string {
	r := []rune(pat)
	n := len(r)
	var b strings.Builder
	for i := 0; i < n; {
		c := r[i]
		i++
		switch c {
		case '*':
			for i < n && r[i] == '*' {
				i++
			}
			b.WriteString(`[^/]*`)
		case '?':
			b.WriteString(`[^/]`)
		case '[':
			j := i
			if j < n && r[j] == '!' {
				j++
			}
			if j < n && r[j] == ']' {
				j++
			}
			for j < n && r[j] != ']' {
				j++
			}
			if j >= n {
				b.WriteString(`\[`)
				continue
			}
			stuff := r[i:j]
			i = j + 1
			negate := false
			if len(stuff) > 0 && stuff[0] == '!' {
				negate = true
				stuff = stuff[1:]
			}
			if len(stuff) == 0 {
				if negate {
					b.WriteString(`[^/]`)
				} else {
					b.WriteString(classAny)
				}
				continue
			}
			b.WriteByte('[')
			if negate {
				b.WriteByte('^')
			}
			for k, ch := range stuff {
				switch {
				case ch == '-' && k > 0 && k < len(stuff)-1:
					b.WriteByte('-')
				case ch < 128 && !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch == ' '):
					b.WriteByte('\\')
					b.WriteRune(ch)
				default:
					b.WriteRune(ch)
				}
			}
			b.WriteByte(']')
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

func fnmatchRegexp(pat string) *regexp.Regexp {
	re, err := regexp.Compile(`\A(?s:` + translateSegment(pat) + `)\z`)
	if err != nil {
		return regexp.MustCompile(`\A` + regexp.QuoteMeta(pat) + `\z`)
	}
	return re
}

func globRegexp(pattern string) (*regexp.Regexp, error) {
	parts := strings.Split(pattern, "/")
	last := len(parts) - 1
	var b strings.Builder
	for idx, part := range parts {
		switch {
		case part == "*":
			if idx < last {
				b.WriteString(`[^/]+/`)
			} else {
				b.WriteString(`[^/]+`)
			}
		case part == "**":
			if idx < last {
				if parts[idx+1] != "**" {
					b.WriteString(`(?:.+/)?`)
				}
			} else {
				b.WriteString(`.*`)
			}
		default:
			if part != "" {
				b.WriteString(translateSegment(part))
			}
			if idx < last {
				b.WriteString("/")
			}
		}
	}
	return regexp.Compile(`\A(?s:` + b.String() + `)\z`)
}
