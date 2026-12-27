package agent

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const binarySniffBytes = 32 * 1024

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
	// Only a match's start is used, and (?U) finds the same one without reading on for the longest match.
	re, err := regexp.Compile("(?U)" + gnuWordBoundaries(req.Pattern))
	if err != nil {
		resp.Error = fsErr(api.FsInvalidPattern, "invalid regular expression: %s", pyRepr(req.Pattern))
		return resp
	}
	var globRe *regexp.Regexp
	if req.Glob != nil {
		globRe = fnmatchRegexp(*req.Glob)
	}

	var files, dirs skippedPaths
	search := func(realFile, logical, base string) error {
		if globRe != nil && !globRe.MatchString(base) {
			return nil
		}
		f, err := os.Open(realFile)
		if err != nil {
			files.add(logical)
			return nil
		}
		defer f.Close()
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
				if loc := re.FindIndex(line); loc != nil {
					if len(resp.Matches) >= grepMatchCap {
						resp.Truncated = true
						return fs.SkipAll
					}
					resp.Matches = append(resp.Matches, api.FsGrepMatch{Path: sanitize(logical), Line: n, Text: clipLine(line, loc[0])})
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					files.add(logical)
				}
				return nil
			}
		}
	}

	if info.IsDir() {
		onDirError := func(rel string) {
			if rel == "." {
				dirs.add(canonical)
			} else {
				dirs.add(joinLogical(canonical, rel))
			}
		}
		_ = w.walk(real, w.pruneMatchers(req.Exclude), onDirError, func(rel string, d fs.DirEntry) error {
			if !d.Type().IsRegular() {
				return nil
			}
			return search(realJoin(real, rel), joinLogical(canonical, rel), d.Name())
		})
	} else {
		_ = search(real, canonical, baseName(canonical))
	}
	var warnings []string
	if files.count > 0 {
		warnings = append(warnings, files.warning("file(s)"))
	}
	if dirs.count > 0 {
		noun := "directory"
		if dirs.count > 1 {
			noun = "directories"
		}
		warnings = append(warnings, dirs.warning(noun))
	}
	if len(warnings) > 0 {
		resp.Error = fsErr(api.FsExecFailed, "%s", strings.Join(warnings, "; "))
		if len(resp.Matches) == 0 {
			resp.Error.Message += "; no other file matches"
		}
	}
	return resp
}

func clipLine(line []byte, at int) string {
	if utf8.RuneCount(line) <= grepLineMax {
		return sanitize(string(line))
	}
	chars := []rune(string(line))
	start := max(0, min(utf8.RuneCount(line[:at])-grepLineWindow/2, len(chars)-grepLineWindow))
	end := start + grepLineWindow
	text := string(chars[start:end])
	if start > 0 {
		text = fmt.Sprintf("[%d chars clipped] %s", start, text)
	}
	if n := len(chars) - end; n > 0 {
		text = fmt.Sprintf("%s [%d chars clipped]", text, n)
	}
	return text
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
