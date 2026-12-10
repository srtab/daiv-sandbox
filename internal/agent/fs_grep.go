package agent

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const binarySniffBytes = 32 * 1024

var (
	errGrepRead = errors.New("unreadable file")
	errGrepFull = errors.New("match cap reached")
)

func (w *Workspace) Grep(req api.FsGrepRequest) api.FsGrepResponse {
	resp := api.FsGrepResponse{Matches: []api.FsGrepMatch{}}
	canonical, real, ferr := w.resolve(req.Path, true)
	if ferr != nil {
		resp.Error = ferr
		return resp
	}
	info, err := os.Stat(real)
	if err != nil {
		switch {
		case notExist(err):
			resp.Error = fsErr(api.FsNotFound, "No such path: %s", req.Path)
		case errors.Is(err, fs.ErrPermission):
			resp.Error = fsErr(api.FsPermissionDenied, "Permission denied: %s", req.Path)
		default:
			resp.Error = fsErr(api.FsExecFailed, "grep failed for %s: %v", req.Path, err)
		}
		return resp
	}
	if f, err := os.Open(real); err != nil {
		resp.Error = fsErr(api.FsPermissionDenied, "Permission denied: %s", req.Path)
		return resp
	} else {
		f.Close()
	}
	re, err := regexp.Compile(gnuWordBoundaries(req.Pattern))
	if err != nil {
		resp.Error = fsErr(api.FsInvalidPattern, "invalid regular expression: %s", pyRepr(req.Pattern))
		return resp
	}
	var globRe *regexp.Regexp
	if req.Glob != nil {
		globRe = fnmatchRegexp(*req.Glob)
	}

	search := func(realFile, logical, base string) error {
		f, err := os.Open(realFile)
		if err != nil {
			return errGrepRead
		}
		defer f.Close()
		if globRe != nil && !globRe.MatchString(base) {
			return nil
		}
		r := bufio.NewReaderSize(f, 64*1024)
		head, _ := r.Peek(binarySniffBytes)
		if bytes.IndexByte(head, 0) >= 0 {
			return nil
		}
		for n := 1; ; n++ {
			line, rerr := r.ReadBytes('\n')
			if len(line) > 0 {
				line = bytes.TrimSuffix(line, []byte("\n"))
				line = bytes.TrimSuffix(line, []byte("\r"))
				if re.Match(line) {
					if len(resp.Matches) >= grepMatchCap {
						resp.Truncated = true
						return errGrepFull
					}
					resp.Matches = append(resp.Matches, api.FsGrepMatch{Path: sanitize(logical), Line: n, Text: sanitize(string(line))})
				}
			}
			if rerr != nil {
				if rerr == io.EOF {
					return nil
				}
				return errGrepRead
			}
		}
	}

	var serr error
	if info.IsDir() {
		serr = w.walk(real, w.pruneMatchers(req.Exclude), func(rel string, d fs.DirEntry) error {
			if !d.Type().IsRegular() {
				return nil
			}
			return search(realJoin(real, rel), joinLogical(canonical, rel), d.Name())
		})
	} else {
		serr = search(real, canonical, baseName(canonical))
	}
	if serr != nil && !errors.Is(serr, errGrepFull) {
		resp.Matches = []api.FsGrepMatch{}
		resp.Truncated = false
		resp.Error = fsErr(api.FsExecFailed, "grep failed for %s: a file could not be read", req.Path)
	}
	return resp
}

func gnuWordBoundaries(pattern string) string {
	var sb strings.Builder
	inClass := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '\\' && i+1 < len(pattern):
			next := pattern[i+1]
			i++
			if !inClass && (next == '<' || next == '>') {
				sb.WriteString(`\b`)
			} else {
				sb.WriteByte(c)
				sb.WriteByte(next)
			}
		case inClass && c == '[' && i+1 < len(pattern) && strings.IndexByte(":.=", pattern[i+1]) >= 0:
			end := strings.Index(pattern[i+2:], pattern[i+1:i+2]+"]")
			if end < 0 {
				sb.WriteByte(c)
				break
			}
			stop := i + 2 + end + 2
			sb.WriteString(pattern[i:stop])
			i = stop - 1
		case inClass:
			sb.WriteByte(c)
			if c == ']' {
				inClass = false
			}
		case c == '[':
			inClass = true
			sb.WriteByte(c)
			if i+1 < len(pattern) && pattern[i+1] == '^' {
				i++
				sb.WriteByte('^')
			}
			if i+1 < len(pattern) && pattern[i+1] == ']' {
				i++
				sb.WriteByte(']')
			}
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}
