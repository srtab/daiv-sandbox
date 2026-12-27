package agent

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

var ErrInvalidArchive = errors.New("invalid archive")

const seedMarkerName = "seeded"

var seedKinds = map[string]bool{"repo": true, "skills": true, "repos": true}

func Seed(ws *Workspace, kind string, r io.Reader) error {
	if !seedKinds[kind] {
		return fmt.Errorf("unknown seed kind %q", kind)
	}
	report, err := extractArchive(filepath.Join(ws.Root, kind), r)
	if err != nil {
		return err
	}
	if report.Count > 0 {
		log.Printf("seed %s: %s", kind, report.Summary())
	}
	return nil
}

func MarkSeeded(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, seedMarkerName), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func IsSeeded(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, seedMarkerName))
	return err == nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidArchive, fmt.Sprintf(format, args...))
}

func openDecompressed(r io.Reader) (io.Reader, func(), error) {
	br := bufio.NewReader(r)
	head, _ := br.Peek(6)
	if len(head) == 0 {
		return nil, nil, invalid("Invalid or truncated archive: empty stream")
	}
	var (
		dr    io.Reader
		err   error
		close = func() {}
	)
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		var gz *gzip.Reader
		if gz, err = gzip.NewReader(br); err == nil {
			dr, close = gz, func() { _ = gz.Close() }
		}
	case bytes.HasPrefix(head, []byte("BZh")):
		dr = bzip2.NewReader(br)
	case bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}):
		dr, err = xz.NewReader(br)
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		var zd *zstd.Decoder
		zd, err = zstd.NewReader(br, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(128<<20))
		if err == nil {
			dr, close = zd, zd.Close
		}
	default:
		dr = br
	}
	if err != nil {
		return nil, nil, invalid("Invalid or truncated archive: %v", err)
	}
	return dr, close, nil
}

func normalizeMemberName(name string) (string, error) {
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	if name == "" || name == "." {
		return "", nil
	}
	if strings.HasPrefix(name, "/") {
		return "", invalid("Archive contains an absolute path: %q", name)
	}
	var parts []string
	for _, seg := range strings.Split(name, "/") {
		switch seg {
		case "", ".":
		case "..":
			return "", invalid("Archive contains a parent-directory traversal path: %q", name)
		default:
			parts = append(parts, seg)
		}
	}
	return strings.Join(parts, "/"), nil
}

func symlinkTargetIsSafe(name, linkname string, seenSymlinks map[string]bool) bool {
	if linkname == "" || strings.HasPrefix(linkname, "/") {
		return false
	}
	joined := linkname
	if parent := path.Dir(name); parent != "." {
		joined = parent + "/" + linkname
	}
	var components []string
	for _, c := range strings.Split(joined, "/") {
		if c != "" && c != "." {
			components = append(components, c)
		}
	}
	var prefix []string
	for i, c := range components {
		if c == ".." {
			if len(prefix) == 0 {
				return false
			}
			prefix = prefix[:len(prefix)-1]
		} else {
			prefix = append(prefix, c)
		}
		if i < len(components)-1 && seenSymlinks[strings.Join(prefix, "/")] {
			return false
		}
	}
	return true
}

func normalizedMode(mode int64, isDir bool) os.FileMode {
	base := mode & 0o777
	m := base | 0o444 | 0o200
	if isDir || base&0o111 != 0 {
		m |= 0o111
	} else {
		m &^= 0o111
	}
	return os.FileMode(m & 0o777)
}

type dirStamp struct {
	path  string
	mtime time.Time
}

type extractor struct {
	dest         string
	root         string
	now          time.Time
	seenDirs     map[string]bool
	seenSymlinks map[string]bool
	dirs         []dirStamp
}

func clearDir(dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dest, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

const maxReportedSkips = 20

type skipReport struct {
	Count int
	Total int
	Names []string
}

func (s *skipReport) Summary() string {
	msg := fmt.Sprintf("Archive sanitization dropped %d of %d members: ", s.Count, s.Total)
	quoted := make([]string, len(s.Names))
	for i, n := range s.Names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	msg += strings.Join(quoted, ", ")
	if s.Count > len(s.Names) {
		msg += ", …"
	}
	return msg
}

func extractArchive(dest string, r io.Reader) (report skipReport, err error) {
	defer func() {
		if err != nil {
			_ = clearDir(dest)
		}
	}()
	if err := clearDir(dest); err != nil {
		return report, err
	}
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return report, err
	}
	dr, closeDecoder, err := openDecompressed(r)
	if err != nil {
		return report, err
	}
	defer closeDecoder()
	x := &extractor{
		dest: dest, root: root, now: time.Now(), seenDirs: map[string]bool{}, seenSymlinks: map[string]bool{},
	}
	tr := tar.NewReader(dr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return report, invalid("Invalid or truncated archive: %v", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, err := normalizeMemberName(h.Name)
		if err != nil {
			return report, err
		}
		if name == "" {
			continue
		}
		if !filepath.IsLocal(name) {
			return report, invalid("Archive member escapes the destination: %q", h.Name)
		}
		ok, err := x.member(h, name, tr)
		if err != nil {
			return report, err
		}
		report.Total++
		if !ok {
			report.Count++
			if len(report.Names) < maxReportedSkips {
				report.Names = append(report.Names, h.Name)
			}
		}
	}
	if err := x.dropEscapedSymlinks(&report); err != nil {
		return report, err
	}
	x.stampDirs()
	if _, err := io.Copy(io.Discard, r); err != nil {
		return report, invalid("Invalid or truncated archive: %v", err)
	}
	return report, nil
}

func (x *extractor) traversesSymlink(name string) bool {
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		if x.seenSymlinks[strings.Join(parts[:i], "/")] {
			return true
		}
	}
	return false
}

func (x *extractor) member(h *tar.Header, name string, body io.Reader) (kept bool, err error) {
	isFile := h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA || h.Typeflag == tar.TypeCont || h.Typeflag == tar.TypeGNUSparse
	isDir := h.Typeflag == tar.TypeDir
	isSym := h.Typeflag == tar.TypeSymlink
	if !isFile && !isDir && !isSym {
		return false, nil
	}
	mtime := h.ModTime
	if mtime.Unix() == 0 {
		mtime = x.now
	}
	if x.traversesSymlink(name) {
		return false, nil
	}
	if !isSym && x.seenSymlinks[name] {
		return false, nil
	}
	if isSym {
		if x.seenDirs[name] || x.seenSymlinks[name] {
			return false, nil
		}
		if !symlinkTargetIsSafe(name, h.Linkname, x.seenSymlinks) {
			return false, nil
		}
		if x.escapes(filepath.Dir(x.real(name)) + string(filepath.Separator) + h.Linkname) {
			return false, nil
		}
		if err := x.ensureParents(name); err != nil {
			return false, err
		}
		if err := x.writeSymlink(name, h.Linkname, mtime); err != nil {
			return false, err
		}
		x.seenSymlinks[name] = true
		return true, nil
	}
	if err := x.ensureParents(name); err != nil {
		return false, err
	}
	mode := normalizedMode(h.Mode, isDir)
	if isDir {
		if !x.seenDirs[name] {
			if err := x.makeDir(name, mode, mtime); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	if err := x.writeFile(name, mode, mtime, body); err != nil {
		return false, err
	}
	return true, nil
}

func (x *extractor) real(name string) string {
	return filepath.Join(x.dest, filepath.FromSlash(name))
}

// escapes resolves p through existing symlinks. A path that does not resolve (a dangling link)
// is left to the lexical checks.
func (x *extractor) escapes(p string) bool {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(x.root, resolved)
	return err != nil || !filepath.IsLocal(rel)
}

func (x *extractor) checkParent(name, p string) error {
	if x.escapes(filepath.Dir(p)) {
		return invalid("Archive member escapes the destination: %q", name)
	}
	return nil
}

// A symlink extracted later can redirect an earlier link's target outside the root.
func (x *extractor) dropEscapedSymlinks(report *skipReport) error {
	for _, name := range slices.Sorted(maps.Keys(x.seenSymlinks)) {
		p := x.real(name)
		if !x.escapes(p) {
			continue
		}
		if err := os.Remove(p); err != nil {
			return err
		}
		report.Count++
		if len(report.Names) < maxReportedSkips {
			report.Names = append(report.Names, name)
		}
	}
	return nil
}

func (x *extractor) ensureParents(name string) error {
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		ancestor := strings.Join(parts[:i], "/")
		if x.seenDirs[ancestor] {
			continue
		}
		if err := x.makeDir(ancestor, 0o755, x.now); err != nil {
			return err
		}
	}
	return nil
}

func (x *extractor) makeDir(name string, mode os.FileMode, mtime time.Time) error {
	p := x.real(name)
	if err := x.checkParent(name, p); err != nil {
		return err
	}
	fi, err := os.Lstat(p)
	switch {
	case err == nil && fi.IsDir():
	case err == nil:
		if err := os.RemoveAll(p); err != nil {
			return err
		}
		fallthrough
	default:
		if err := os.Mkdir(p, 0o700); err != nil {
			return err
		}
	}
	if err := os.Chmod(p, mode); err != nil {
		return err
	}
	x.seenDirs[name] = true
	x.dirs = append(x.dirs, dirStamp{p, mtime})
	return nil
}

func (x *extractor) clearLeaf(p string) error {
	if _, err := os.Lstat(p); err == nil {
		return os.RemoveAll(p)
	}
	return nil
}

// archiveReader keeps the error that ended reading r, to tell a bad archive from a failed write.
type archiveReader struct {
	r   io.Reader
	err error
}

func (a *archiveReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && err != io.EOF {
		a.err = err
	}
	return n, err
}

func (x *extractor) writeFile(name string, mode os.FileMode, mtime time.Time, body io.Reader) error {
	p := x.real(name)
	if err := x.checkParent(name, p); err != nil {
		return err
	}
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
		maps.DeleteFunc(x.seenDirs, func(dir string, _ bool) bool { return dir == name || strings.HasPrefix(dir, name+"/") })
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	src := &archiveReader{r: body}
	_, cpErr := io.Copy(f, src)
	if cpErr == nil {
		cpErr = f.Chmod(mode)
	}
	if err := f.Close(); cpErr == nil {
		cpErr = err
	}
	if cpErr != nil {
		if src.err != nil {
			return invalid("Invalid or truncated archive: %v", src.err)
		}
		return cpErr
	}
	return os.Chtimes(p, mtime, mtime)
}

func (x *extractor) writeSymlink(name, target string, mtime time.Time) error {
	p := x.real(name)
	if err := x.checkParent(name, p); err != nil {
		return err
	}
	if err := x.clearLeaf(p); err != nil {
		return err
	}
	if err := os.Symlink(target, p); err != nil {
		return err
	}
	return lchtimes(p, mtime)
}

func (x *extractor) stampDirs() {
	for i := len(x.dirs) - 1; i >= 0; i-- {
		_ = os.Chtimes(x.dirs[i].path, x.dirs[i].mtime, x.dirs[i].mtime)
	}
}

func lchtimes(p string, t time.Time) error {
	ts := []syscall.Timespec{syscall.NsecToTimespec(t.UnixNano()), syscall.NsecToTimespec(t.UnixNano())}
	bp, err := syscall.BytePtrFromString(p)
	if err != nil {
		return err
	}
	atFDCWD := -100
	const atSymlinkNoFollow = 0x100
	_, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(atFDCWD), uintptr(unsafe.Pointer(bp)), uintptr(unsafe.Pointer(&ts[0])), atSymlinkNoFollow, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}
