package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEchoHashesAuthorization(t *testing.T) {
	srv := httptest.NewServer(newHandler(t.TempDir(), "git"))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/echo?x=1", nil)
	req.Header.Set("Authorization", "Bearer CANARY")
	req.Header.Set("X-Probe", "p")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(raw), "CANARY") {
		t.Fatalf("echo leaked the token: %s", raw)
	}
	var got echoReply
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("Bearer CANARY"))
	if got.AuthorizationSHA256 == nil || *got.AuthorizationSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("authorization_sha256 = %v", got.AuthorizationSHA256)
	}
	if got.Method != "POST" || got.Path != "/echo" || got.Query != "x=1" || got.Headers["X-Probe"] != "p" {
		t.Fatalf("unexpected echo: %+v", got)
	}
	if _, ok := got.Headers["Authorization"]; ok {
		t.Fatal("Authorization reported as a header")
	}
}

func TestEchoWithoutAuthorization(t *testing.T) {
	rec := httptest.NewRecorder()
	newHandler(t.TempDir(), "git").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/echo", nil))
	var got echoReply
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.AuthorizationSHA256 != nil {
		t.Fatalf("authorization_sha256 = %q, want null", *got.AuthorizationSHA256)
	}
}

func TestBlobIsDeterministic(t *testing.T) {
	srv := httptest.NewServer(newHandler(t.TempDir(), "git"))
	defer srv.Close()

	digest := func() string {
		resp, err := http.Get(srv.URL + "/blob/200m")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.ContentLength != blobSize {
			t.Fatalf("Content-Length = %d", resp.ContentLength)
		}
		h := sha256.New()
		n, err := io.Copy(h, resp.Body)
		if err != nil || n != blobSize {
			t.Fatalf("read %d bytes: %v", n, err)
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	if a, b := digest(), digest(); a != b {
		t.Fatalf("blob differs between requests: %s != %s", a, b)
	}
}

func TestGitSmartHTTP(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "--bare", "-q", filepath.Join(root, "demo.git")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	srv := httptest.NewServer(newHandler(root, "git"))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/git/demo.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/x-git-upload-pack-advertisement" {
		t.Fatalf("status %d, content type %q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	resp, err = http.Get(srv.URL + "/git/missing.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing repo: status %d", resp.StatusCode)
	}
}
