package agent

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
)

const (
	emptyFileSentinel = "System reminder: File exists but has empty contents"
	readTruncMarker   = "\n\n[Output truncated: exceeded the 512000-byte read limit. " +
		"Continue with a larger offset or smaller limit to read the rest.]"
)

func (w *Workspace) readRegular(real, logical string, notFoundMsg string) ([]byte, *api.FsError) {
	info, err := os.Stat(real)
	if err != nil {
		if notExist(err) {
			return nil, fsErr(api.FsNotFound, "%s", notFoundMsg)
		}
		if errors.Is(err, fs.ErrPermission) {
			return nil, fsErr(api.FsPermissionDenied, "Permission denied: %s", logical)
		}
		return nil, fsErr(api.FsExecFailed, "stat failed for %s: %v", logical, err)
	}
	if info.IsDir() {
		return nil, fsErr(api.FsIsADirectory, "Is a directory: %s", logical)
	}
	if !info.Mode().IsRegular() {
		return nil, fsErr(api.FsNotFound, "%s", notFoundMsg)
	}
	data, err := os.ReadFile(real)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, fsErr(api.FsPermissionDenied, "Permission denied: %s", logical)
		}
		return nil, fsErr(api.FsExecFailed, "read failed for %s: %v", logical, err)
	}
	return data, nil
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, s[start:i])
			i += size
			start = i
		case '\r':
			lines = append(lines, s[start:i])
			i += size
			if i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
		default:
			i += size
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func readPage(s []byte, offset, limit int) (content []byte, total, count int) {
	if content, total, count, ok := pageFast(s, offset, limit); ok {
		return content, total, count
	}
	page, total, count := pageSlow(string(s), offset, limit)
	return []byte(page), total, count
}

func pageSlow(s string, offset, limit int) (content string, total, count int) {
	lines := splitLines(s)
	end := len(lines)
	if offset < len(lines) && limit < len(lines)-offset {
		end = offset + limit
	}
	var page []string
	if offset < len(lines) {
		page = lines[offset:end]
	}
	return strings.Join(page, "\n"), len(lines), len(page)
}

// lineBreakLead marks the first byte of every line break splitLines knows other than \n.
var lineBreakLead = [256]bool{'\r': true, '\v': true, '\f': true, 0x1c: true, 0x1d: true, 0x1e: true, 0xC2: true, 0xE2: true}

func pageFast(s []byte, offset, limit int) (content []byte, total, count int, ok bool) {
	for i, b := range s {
		if !lineBreakLead[b] {
			continue
		}
		switch {
		case b == 0xC2 && (i+1 >= len(s) || s[i+1] != 0x85):
		case b == 0xE2 && (i+2 >= len(s) || s[i+1] != 0x80 || (s[i+2] != 0xA8 && s[i+2] != 0xA9)):
		default:
			return nil, 0, 0, false
		}
	}
	total = bytes.Count(s, []byte{'\n'})
	if s[len(s)-1] != '\n' {
		total++
	}
	if offset >= total {
		return nil, total, 0, true
	}
	count = min(limit, total-offset)
	start := 0
	for range offset {
		start += bytes.IndexByte(s[start:], '\n') + 1
	}
	stop := start
	for range count {
		next := bytes.IndexByte(s[stop:], '\n')
		if next < 0 {
			stop = len(s)
			break
		}
		stop += next + 1
	}
	if stop > start && s[stop-1] == '\n' {
		stop--
	}
	return s[start:stop], total, count, true
}

func (w *Workspace) Read(req api.FsReadRequest) api.FsReadResponse {
	resp, body := w.ReadRaw(req)
	if resp.Encoding == nil {
		return resp
	}
	content := string(body)
	if *resp.Encoding == "base64" {
		content = base64.StdEncoding.EncodeToString(body)
	}
	resp.Content = &content
	return resp
}

func (w *Workspace) ReadRaw(req api.FsReadRequest) (api.FsReadResponse, []byte) {
	var resp api.FsReadResponse
	_, real, ferr := w.resolve(req.Path, false)
	if ferr != nil {
		resp.Error = ferr
		return resp, nil
	}
	raw, ferr := w.readRegular(real, req.Path, "No such file: "+req.Path)
	if ferr != nil {
		if ferr.Code == api.FsIsADirectory {
			ferr.Message += " (use fs/ls to list it)"
		}
		resp.Error = ferr
		return resp, nil
	}
	if !utf8.Valid(raw) {
		if len(raw) > ReadMaxBytes {
			resp.Error = fsErr(api.FsTooLarge, "Binary file exceeds maximum preview size of %d bytes", ReadMaxBytes)
			return resp, nil
		}
		enc := "base64"
		resp.Encoding = &enc
		return resp, raw
	}
	enc := "utf-8"
	resp.Encoding = &enc
	if len(raw) == 0 {
		return resp, []byte(emptyFileSentinel)
	}
	offset, limit := max(req.Offset, 0), req.Limit
	if limit <= 0 {
		limit = readDefaultLimit
	}
	content, total, count := readPage(raw, offset, limit)
	if offset > 0 && count == 0 {
		resp.Encoding = nil
		resp.Error = fsErr(api.FsInvalidOffset, "Line offset %d exceeds file length (%d lines)", offset, total)
		return resp, nil
	}
	endLine := offset + count
	if len(content) > ReadMaxBytes {
		cut := content[:ReadMaxBytes-len(readTruncMarker)]
		for len(cut) > 0 && !utf8.Valid(cut) {
			cut = cut[:len(cut)-1]
		}
		content = append(slices.Clip(cut), readTruncMarker...)
		endLine = offset + bytes.Count(cut, []byte{'\n'})
		resp.Truncated = true
	}
	resp.TotalLines, resp.EndLine = &total, &endLine
	return resp, content
}
