package node

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"hash/crc32"
	"reflect"
	"strings"
	"testing"

	"github.com/srtab/daiv-sandbox/poc/internal/driver"
)

type zipMember struct {
	name, content string
	attrs         uint32
}

func zipOf(t *testing.T, members ...zipMember) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, m := range members {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: m.name, Method: zip.Deflate, ExternalAttrs: m.attrs})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(m.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var testDigest = strings.Repeat("ab", 32)

func TestExtensionFilesRootedAtDigest(t *testing.T) {
	archive := zipOf(t,
		zipMember{name: "manifest.json", content: `{"name":"x"}`},
		zipMember{name: "js/"},
		zipMember{name: "js/bg.js", content: "bg"},
		zipMember{name: "./icons/../icon.png", content: "png"},
		zipMember{name: "a//b/c.txt", content: "c"},
	)
	files, err := extensionFiles(archive, testDigest)
	if err != nil {
		t.Fatal(err)
	}
	root := "/opt/daiv/extension/" + testDigest
	dir := func(p string) driver.InitFile {
		return driver.InitFile{Path: p, Dir: true, Mode: 0o755, UID: 1000, GID: 1000}
	}
	file := func(p, content string) driver.InitFile {
		return driver.InitFile{Path: p, Mode: 0o644, UID: 1000, GID: 1000, Content: []byte(content)}
	}
	want := []driver.InitFile{
		dir(root),
		file(root+"/manifest.json", `{"name":"x"}`),
		dir(root + "/js"),
		file(root+"/js/bg.js", "bg"),
		file(root+"/icon.png", "png"),
		dir(root + "/a"),
		dir(root + "/a/b"),
		file(root+"/a/b/c.txt", "c"),
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("files:\n got %+v\nwant %+v", files, want)
	}
}

func TestExtensionFilesRefuses(t *testing.T) {
	manifest := zipMember{name: "manifest.json", content: "{}"}
	for _, tc := range []struct {
		name    string
		archive []byte
		detail  string
	}{
		{"dot-dot", zipOf(t, manifest, zipMember{name: "../evil.js", content: "x"}),
			`extension archive has an unsafe member: "../evil.js"`},
		{"absolute", zipOf(t, manifest, zipMember{name: "/etc/evil.js", content: "x"}),
			`extension archive has an unsafe member: "/etc/evil.js"`},
		{"backslash", zipOf(t, manifest, zipMember{name: `js\evil.js`, content: "x"}),
			`extension archive has an unsafe member: "js\\evil.js"`},
		{"symlink", zipOf(t, manifest, zipMember{name: "link.js", content: "/etc/passwd", attrs: 0o120777 << 16}),
			`extension archive has an unsafe member: "link.js"`},
		{"no-manifest", zipOf(t, zipMember{name: "background.js", content: "x"}), "extension archive has no manifest.json"},
		{"not-a-zip", []byte("PK but not a zip"), "extension archive is not a zip file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, err := extensionFiles(tc.archive, testDigest)
			if files != nil {
				t.Errorf("files %+v for a refused archive", files)
			}
			wantHTTPError(t, err, 422, tc.detail)
		})
	}
}

func TestExtensionFilesStopsAtActualBytes(t *testing.T) {
	old := maxExtensionBytes
	maxExtensionBytes = 1 << 10
	t.Cleanup(func() { maxExtensionBytes = old })

	data := bytes.Repeat([]byte("x"), 2<<10)
	var comp bytes.Buffer
	fw, err := flate.NewWriter(&comp, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	if w, err := zw.Create("manifest.json"); err != nil {
		t.Fatal(err)
	} else if _, err := w.Write([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	w, err := zw.CreateRaw(&zip.FileHeader{
		Name: "bomb.js", Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(data),
		CompressedSize64: uint64(comp.Len()), UncompressedSize64: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(comp.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = extensionFiles(b.Bytes(), testDigest)
	wantHTTPError(t, err, 422, "extension archive is too large")

	maxExtensionBytes = 64 << 10
	_, err = extensionFiles(b.Bytes(), testDigest)
	wantHTTPError(t, err, 422, "extension archive is not a zip file")
}
