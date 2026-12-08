package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"

	"github.com/srtab/daiv-sandbox/poc/internal/driver"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func decodeAuth(t *testing.T, encoded string) registry.AuthConfig {
	t.Helper()
	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("auth is not base64url: %v", err)
	}
	var a registry.AuthConfig
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("auth is not JSON: %v", err)
	}
	return a
}

func TestLoadDockerConfigMissingFileIsAnonymous(t *testing.T) {
	c, err := loadDockerConfig(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if enc, helper, err := c.registryAuth("ghcr.io/acme/app:1"); enc != "" || helper || err != nil {
		t.Fatalf("registryAuth = %q, %v, %v; want anonymous", enc, helper, err)
	}
	if c, err := loadDockerConfig(""); err != nil || len(c.auths) != 0 {
		t.Fatalf("empty path: %v, %v", c, err)
	}
}

func TestLoadDockerConfigInvalidJSON(t *testing.T) {
	p := writeConfig(t, `{"auths": `)
	_, err := loadDockerConfig(p)
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("err = %v, want an error naming %s", err, p)
	}
}

func TestRegistryAuthLookup(t *testing.T) {
	basic := base64.StdEncoding.EncodeToString([]byte("user:pa:ss"))
	cases := []struct {
		name, key, entry, ref string
		want                  *registry.AuthConfig
	}{
		{"hub alias unqualified", "https://index.docker.io/v1/", `{"auth":"` + basic + `"}`, "alpine:3.20", &registry.AuthConfig{Username: "user", Password: "pa:ss"}},
		{"hub alias qualified", "https://index.docker.io/v1/", `{"auth":"` + basic + `"}`, "docker.io/library/alpine", &registry.AuthConfig{Username: "user", Password: "pa:ss"}},
		{"hub bare host key", "docker.io", `{"auth":"` + basic + `"}`, "alpine", &registry.AuthConfig{Username: "user", Password: "pa:ss"}},
		{"host", "ghcr.io", `{"auth":"` + basic + `"}`, "ghcr.io/acme/app:1", &registry.AuthConfig{Username: "user", Password: "pa:ss"}},
		{"scheme ignored", "https://ghcr.io", `{"auth":"` + basic + `"}`, "ghcr.io/acme/app:1", &registry.AuthConfig{Username: "user", Password: "pa:ss"}},
		{"path ignored", "https://ghcr.io/v2/", `{"auth":"` + basic + `"}`, "ghcr.io/acme/app:1", &registry.AuthConfig{Username: "user", Password: "pa:ss"}},
		{"port kept", "registry.local:5000", `{"username":"u","password":"p"}`, "registry.local:5000/team/img", &registry.AuthConfig{Username: "u", Password: "p"}},
		{"port mismatch", "registry.local", `{"username":"u","password":"p"}`, "registry.local:5000/team/img", nil},
		{"identity token", "ghcr.io", `{"identitytoken":"tok"}`, "ghcr.io/acme/app:1", &registry.AuthConfig{IdentityToken: "tok"}},
		{"no entry", "", "", "quay.io/x/y", nil},
		{"other host", "ghcr.io", `{"auth":"` + basic + `"}`, "quay.io/x/y", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{}`
			if tc.key != "" {
				body = `{"auths":{"` + tc.key + `":` + tc.entry + `}}`
			}
			c, err := loadDockerConfig(writeConfig(t, body))
			if err != nil {
				t.Fatal(err)
			}
			enc, helper, err := c.registryAuth(tc.ref)
			if err != nil || helper {
				t.Fatalf("err = %v, helperOnly = %v", err, helper)
			}
			if tc.want == nil {
				if enc != "" {
					t.Fatal("got credentials, want anonymous")
				}
				return
			}
			got := decodeAuth(t, enc)
			if got.Username != tc.want.Username || got.Password != tc.want.Password || got.IdentityToken != tc.want.IdentityToken {
				t.Fatal("decoded credentials differ from the config entry")
			}
		})
	}
}

func TestRegistryAuthEmptyEntryWithHelper(t *testing.T) {
	c, err := loadDockerConfig(writeConfig(t, `{"auths":{"ghcr.io":{}},"credsStore":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	enc, helper, err := c.registryAuth("ghcr.io/acme/app:1")
	if enc != "" || !helper || err != nil {
		t.Fatalf("registryAuth = %q, %v, %v; want anonymous, helperOnly", enc, helper, err)
	}
	c, err = loadDockerConfig(writeConfig(t, `{"auths":{"ghcr.io":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if enc, helper, err := c.registryAuth("ghcr.io/acme/app:1"); enc != "" || helper || err != nil {
		t.Fatalf("registryAuth = %q, %v, %v; want plain anonymous", enc, helper, err)
	}
}

func TestLoadDockerConfigRejectsBadAuthEntry(t *testing.T) {
	notBase64 := "!!not-base64-secret!!"
	noColon := base64.StdEncoding.EncodeToString([]byte("nocolonsecret"))
	for name, val := range map[string]string{"base64": notBase64, "user:pass": noColon} {
		t.Run(name, func(t *testing.T) {
			p := writeConfig(t, `{"auths":{"ghcr.io":{"auth":"`+val+`"}}}`)
			_, err := loadDockerConfig(p)
			if err == nil || !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), "ghcr.io") {
				t.Fatalf("err = %v, want an error naming the path and ghcr.io", err)
			}
			if strings.Contains(err.Error(), val) || strings.Contains(err.Error(), "secret") {
				t.Fatal("error leaks the auth value")
			}
			if _, err := New(Options{DockerConfig: p}); err == nil {
				t.Fatal("New accepted a bad auth entry")
			}
		})
	}
}

func TestPullMalformedReferenceIsUnavailable(t *testing.T) {
	c, _ := recordingDaemon(t)
	d := &Driver{c: c, apiTimeout: time.Second, callTimeout: time.Second, pullTimeout: time.Second}
	err := d.PullImage(context.Background(), "UPPER//bad ref")
	if !errors.Is(err, driver.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestPullHelperOnlySendsNoAuthAndCredentialsSkipWarning(t *testing.T) {
	c, pulls := recordingDaemon(t)
	cfg, err := loadDockerConfig(writeConfig(t, `{"auths":{"ghcr.io":{"username":"u","password":"p"},"quay.io":{}},"credsStore":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	d := &Driver{c: c, apiTimeout: time.Second, callTimeout: time.Second, pullTimeout: time.Second, auth: cfg}
	for _, ref := range []string{"ghcr.io/acme/app:1", "quay.io/x/y"} {
		if err := d.PullImage(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
	}
	got := pulls()
	if a := decodeAuth(t, got[0].auth); a.Username != "u" || a.Password != "p" {
		t.Fatal("ghcr.io pull did not carry the credentials")
	}
	if got[1].auth != "" {
		t.Fatal("helper-only pull sent X-Registry-Auth")
	}
	if strings.Contains(buf.String(), "ghcr.io") || strings.Count(buf.String(), "level=WARN") != 1 || !strings.Contains(buf.String(), "quay.io") {
		t.Fatalf("warnings wrong:\n%s", buf.String())
	}
}

func TestRegistryAuthHelperOnly(t *testing.T) {
	for name, body := range map[string]string{
		"credsStore":  `{"credsStore":"desktop"}`,
		"credHelpers": `{"credHelpers":{"ghcr.io":"gh"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, err := loadDockerConfig(writeConfig(t, body))
			if err != nil {
				t.Fatal(err)
			}
			enc, helper, err := c.registryAuth("ghcr.io/acme/app:1")
			if enc != "" || !helper || err != nil {
				t.Fatalf("registryAuth = %q, %v, %v; want anonymous, helperOnly", enc, helper, err)
			}
		})
	}
}

type recordedPull struct{ ref, auth string }

func recordingDaemon(t *testing.T) (*client.Client, func() []recordedPull) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var pulls []recordedPull
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create") {
			mu.Lock()
			pulls = append(pulls, recordedPull{r.URL.Query().Get("fromImage"), r.Header.Get("X-Registry-Auth")})
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"status":"done"}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	c, err := client.NewClientWithOpts(client.WithHost("unix://"+sock), client.WithVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, func() []recordedPull {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedPull(nil), pulls...)
	}
}

func TestPullSendsRegistryAuth(t *testing.T) {
	c, pulls := recordingDaemon(t)
	cfg, err := loadDockerConfig(writeConfig(t, `{"auths":{"ghcr.io":{"username":"u","password":"p"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{c: c, apiTimeout: time.Second, callTimeout: time.Second, pullTimeout: time.Second, auth: cfg}
	for _, ref := range []string{"ghcr.io/acme/app:1", "alpine:3.20"} {
		if err := d.PullImage(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
	}
	got := pulls()
	if len(got) != 2 {
		t.Fatalf("pulls = %d, want 2", len(got))
	}
	if a := decodeAuth(t, got[0].auth); a.Username != "u" || a.Password != "p" {
		t.Fatal("ghcr.io pull did not carry the configured credentials")
	}
	if got[1].auth != "" {
		t.Fatal("alpine pull sent X-Registry-Auth, want anonymous")
	}
}

func TestPullWarnsOncePerHelperHost(t *testing.T) {
	c, _ := recordingDaemon(t)
	cfg, err := loadDockerConfig(writeConfig(t, `{"credsStore":"desktop"}`))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	d := &Driver{c: c, apiTimeout: time.Second, callTimeout: time.Second, pullTimeout: time.Second, auth: cfg}
	for _, ref := range []string{"ghcr.io/acme/app:1", "ghcr.io/acme/other:2", "quay.io/x/y"} {
		if err := d.PullImage(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
	}
	out := buf.String()
	if n := strings.Count(out, "ghcr.io"); n != 1 {
		t.Fatalf("ghcr.io warned %d times, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "level=WARN"); n != 2 {
		t.Fatalf("warnings = %d, want 2 (one per host):\n%s", n, out)
	}
}
