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
	"os"
	"path"
	"path/filepath"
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
	skipped, err := extractArchive(filepath.Join(ws.Root, kind), r)
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		log.Printf("seed %s: archive sanitization dropped %d members: %s", kind, len(skipped), strings.Join(skipped, ", "))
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

func openDecompressed(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	head, _ := br.Peek(6)
	if len(head) == 0 {
		return nil, invalid("Invalid or truncated archive: empty stream")
	}
	var (
		dr  io.Reader
		err error
	)
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		dr, err = gzip.NewReader(br)
	case bytes.HasPrefix(head, []byte("BZh")):
		dr = bzip2.NewReader(br)
	case bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}):
		dr, err = xz.NewReader(br)
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		dr, err = zstd.NewReader(br)
	default:
		dr = br
	}
	if err != nil {
		return nil, invalid("Invalid or truncated archive: %v", err)
	}
	return dr, nil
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
	return os.FileMode(m)
}

type dirStamp struct {
	path  string
	mtime time.Time
}

type extractor struct {
	dest         string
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

func extractArchive(dest string, r io.Reader) (skipped []string, err error) {
	if err := clearDir(dest); err != nil {
		return nil, err
	}
	dr, err := openDecompressed(r)
	if err != nil {
		return nil, err
	}
	x := &extractor{
		dest: dest, now: time.Now(), seenDirs: map[string]bool{}, seenSymlinks: map[string]bool{},
	}
	tr := tar.NewReader(dr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return skipped, invalid("Invalid or truncated archive: %v", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, err := normalizeMemberName(h.Name)
		if err != nil {
			return skipped, err
		}
		if name == "" {
			continue
		}
		ok, err := x.member(h, name, tr)
		if err != nil {
			return skipped, err
		}
		if !ok {
			skipped = append(skipped, h.Name)
		}
	}
	x.stampDirs()
	return skipped, nil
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
	isFile := h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA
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

func (x *extractor) writeFile(name string, mode os.FileMode, mtime time.Time, body io.Reader) error {
	p := x.real(name)
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(f, body)
	if cpErr == nil {
		cpErr = f.Chmod(mode)
	}
	if err := f.Close(); cpErr == nil {
		cpErr = err
	}
	if cpErr != nil {
		if errors.Is(cpErr, io.ErrUnexpectedEOF) || errors.Is(cpErr, tar.ErrHeader) {
			return invalid("Invalid or truncated archive: %v", cpErr)
		}
		return cpErr
	}
	return os.Chtimes(p, mtime, mtime)
}

func (x *extractor) writeSymlink(name, target string, mtime time.Time) error {
	p := x.real(name)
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
