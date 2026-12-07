package node

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/srtab/daiv-sandbox/poc/internal/driver"
)

const extensionRoot = "/opt/daiv/extension"

// maxExtensionBytes bounds the uploaded archive and, counted as inflated, its unpacked members.
var maxExtensionBytes int64 = 64 << 20

func extensionPath(digest string) string { return extensionRoot + "/" + digest }

func extensionInvalid(detail string) error {
	return detailError(http.StatusUnprocessableEntity, detail)
}

// extensionFiles unpacks the extension zip under its digest, refusing links and paths that escape it,
// as today's extension_tar does.
func extensionFiles(archive []byte, digest string) ([]driver.InitFile, error) {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil && !(errors.Is(err, zip.ErrInsecurePath) && zr != nil) {
		return nil, extensionInvalid("extension archive is not a zip file")
	}
	root := extensionPath(digest)
	files := []driver.InitFile{extensionDir(root)}
	dirs := map[string]bool{root: true}
	var total int64
	manifest := false
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		clean := path.Clean(f.Name)
		if unsafeMember(f, clean) {
			return nil, extensionInvalid(fmt.Sprintf("extension archive has an unsafe member: %q", f.Name))
		}
		content, err := inflate(f, maxExtensionBytes-total)
		if err != nil {
			return nil, err
		}
		total += int64(len(content))
		dir := root
		for _, part := range strings.Split(path.Dir(clean), "/") {
			if part == "." {
				break
			}
			dir += "/" + part
			if !dirs[dir] {
				dirs[dir] = true
				files = append(files, extensionDir(dir))
			}
		}
		files = append(files, driver.InitFile{Path: root + "/" + clean, Mode: 0o644, UID: browserUID, GID: browserUID, Content: content})
		manifest = manifest || clean == "manifest.json"
	}
	if !manifest {
		return nil, extensionInvalid("extension archive has no manifest.json")
	}
	return files, nil
}

func extensionDir(p string) driver.InitFile {
	return driver.InitFile{Path: p, Dir: true, Mode: 0o755, UID: browserUID, GID: browserUID}
}

func unsafeMember(f *zip.File, clean string) bool {
	const typeMask, symlink = 0o170000, 0o120000
	name := f.Name
	return strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") || clean == "." || clean == ".." ||
		strings.HasPrefix(clean, "../") || (f.ExternalAttrs>>16)&typeMask == symlink
}

// inflate decompresses f itself so the cap holds on the bytes produced, whatever the headers claim.
func inflate(f *zip.File, room int64) ([]byte, error) {
	notZip := extensionInvalid("extension archive is not a zip file")
	raw, err := f.OpenRaw()
	if err != nil {
		return nil, notZip
	}
	var r io.Reader
	switch f.Method {
	case zip.Store:
		r = raw
	case zip.Deflate:
		fr := flate.NewReader(raw)
		defer fr.Close()
		r = fr
	default:
		return nil, notZip
	}
	sum := crc32.NewIEEE()
	content, err := io.ReadAll(io.TeeReader(io.LimitReader(r, room+1), sum))
	switch {
	case int64(len(content)) > room:
		return nil, extensionInvalid("extension archive is too large")
	case err != nil, uint64(len(content)) != f.UncompressedSize64, sum.Sum32() != f.CRC32:
		return nil, notZip
	}
	return content, nil
}
