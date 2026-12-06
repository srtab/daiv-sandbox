package agent

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
)

func normalizeMode(mode uint32) os.FileMode {
	base := mode & 0o777
	m := base | 0o444 | 0o200
	if base&0o111 != 0 {
		m |= 0o111
	} else {
		m &^= 0o111
	}
	return os.FileMode(m)
}

func (w *Workspace) Write(path string, mode uint32, content io.Reader) api.FsWriteResponse {
	_, real, ferr := w.resolve(path, false)
	if ferr != nil {
		return api.FsWriteResponse{Error: ferr}
	}
	if _, err := os.Lstat(real); err == nil {
		return api.FsWriteResponse{Error: fsErr(api.FsAlreadyExists,
			"Cannot write to %s because it already exists. Read and then make an edit, or write to a new path.", path)}
	}
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		return api.FsWriteResponse{Error: fsErr(api.FsExecFailed, "write staging failed for %s: %v", pyRepr(path), err)}
	}
	f, err := os.OpenFile(real, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return api.FsWriteResponse{Error: fsErr(api.FsAlreadyExists,
				"Cannot write to %s because it already exists. Read and then make an edit, or write to a new path.", path)}
		}
		return api.FsWriteResponse{Error: fsErr(api.FsExecFailed, "Failed to write %s: %v", path, err)}
	}
	_, err = io.Copy(f, content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(real, normalizeMode(mode))
	}
	if err != nil {
		os.Remove(real)
		return api.FsWriteResponse{Error: fsErr(api.FsExecFailed, "Failed to write %s: %v", path, err)}
	}
	return api.FsWriteResponse{}
}

func (w *Workspace) Edit(req api.FsEditRequest) api.FsEditResponse {
	_, real, ferr := w.resolve(req.Path, false)
	if ferr != nil {
		return api.FsEditResponse{Error: ferr}
	}
	raw, ferr := w.readRegular(real, req.Path, "No such file: "+req.Path)
	if ferr != nil {
		return api.FsEditResponse{Error: ferr}
	}
	if !utf8.Valid(raw) {
		return api.FsEditResponse{Error: fsErr(api.FsNotATextFile, "Not a text file: %s", req.Path)}
	}
	text := string(raw)
	count, result, errCode, errMsg := replaceText(text, req.Old, req.New, req.ReplaceAll)
	if errMsg != "" {
		return api.FsEditResponse{Error: &api.FsError{Code: errCode, Message: errMsg}}
	}
	if err := os.WriteFile(real, []byte(result), 0o644); err != nil {
		return api.FsEditResponse{Error: fsErr(api.FsExecFailed, "Failed to write %s: %v", req.Path, err)}
	}
	if err := os.Chmod(real, 0o644); err != nil {
		return api.FsEditResponse{Error: fsErr(api.FsExecFailed, "Failed to write %s: %v", req.Path, err)}
	}
	return api.FsEditResponse{Occurrences: &count}
}

func toCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

func replaceText(text, old, repl string, replaceAll bool) (int, string, api.FsErrorCode, string) {
	oldLF := strings.ReplaceAll(old, "\r\n", "\n")
	newLF := strings.ReplaceAll(repl, "\r\n", "\n")
	candidates := [][2]string{{old, repl}, {toCRLF(old), toCRLF(repl)}, {oldLF, newLF}}
	count := 0
	matchedOld, matchedNew := old, repl
	for _, c := range candidates {
		if n := strings.Count(text, c[0]); n >= 1 {
			matchedOld, matchedNew, count = c[0], c[1], n
			break
		}
	}
	if count == 0 {
		textLF := strings.ReplaceAll(text, "\r\n", "\n")
		if strings.HasSuffix(oldLF, "\n") && len(oldLF) > 1 && strings.HasSuffix(textLF, strings.TrimSuffix(oldLF, "\n")) {
			stripped := strings.TrimSuffix(oldLF, "\n")
			n := strings.Count(textLF, stripped)
			if n == 1 {
				return 0, "", api.FsStringNotFound, "old_string ends with a newline, but the file does not end with a newline. " +
					"Retry with the trailing newline removed from old_string " +
					"(and from new_string if it also ends with a newline)."
			}
			return 0, "", api.FsStringNotFound, "old_string ends with a newline, but the file does not end with a newline. " +
				"With the trailing newline removed, old_string would appear " + strconv.Itoa(n) + " times in the file. " +
				"Retry with the trailing newline removed and add surrounding context so the match is unique."
		}
		return 0, "", api.FsStringNotFound, "string_not_found"
	}
	if count > 1 && !replaceAll {
		return 0, "", api.FsMultipleOccurrences, "String appears " + strconv.Itoa(count) + " times in file. " +
			"Use replace_all=True to replace all instances, or provide a more specific string with surrounding context."
	}
	n := 1
	if replaceAll {
		n = -1
	}
	return count, strings.Replace(text, matchedOld, matchedNew, n), "", ""
}

func (w *Workspace) Delete(req api.FsDeleteRequest) api.FsDeleteResponse {
	_, real, ferr := w.resolve(req.Path, false)
	if ferr != nil {
		return api.FsDeleteResponse{Error: ferr}
	}
	info, err := os.Stat(real)
	if err != nil {
		if notExist(err) {
			return api.FsDeleteResponse{}
		}
		return api.FsDeleteResponse{Error: fsErr(api.FsExecFailed, "rm failed: %v", err)}
	}
	if info.IsDir() {
		return api.FsDeleteResponse{Error: fsErr(api.FsIsADirectory, "Is a directory: %s", req.Path)}
	}
	if err := os.Remove(real); err != nil && !notExist(err) {
		return api.FsDeleteResponse{Error: fsErr(api.FsExecFailed, "rm failed: %v", err)}
	}
	return api.FsDeleteResponse{Removed: true}
}
