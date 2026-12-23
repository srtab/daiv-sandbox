package agent

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const debianCerts = "etc/ssl/certs/ca-certificates.crt"

// TestRuncHelper is the wrapper in a process of its own: it execs, and it takes signals.
func TestRuncHelper(t *testing.T) {
	if os.Getenv("RUNC_HELPER") == "" {
		t.Skip("only run by the tests below")
	}
	os.Exit(runRunc(os.Getenv("RUNC_HELPER"), append([]string{"runc"}, os.Args[slices.Index(os.Args, "--")+1:]...), os.Getenv("RUNC_CA")))
}

type runcRig struct {
	t                      *testing.T
	bundle, rootfs, ca     string
	caPEM, rootPEM, ownPEM []byte
}

func testCert(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func newRuncRig(t *testing.T, env ...string) *runcRig {
	t.Helper()
	r := &runcRig{t: t, bundle: t.TempDir(), ca: t.TempDir(), caPEM: testCert(t), rootPEM: testCert(t), ownPEM: testCert(t)}
	r.rootfs = filepath.Join(r.bundle, "rootfs")
	r.write(filepath.Join(r.ca, CACertFile), r.caPEM)
	r.write(filepath.Join(r.ca, CABundleFile), slices.Concat(r.rootPEM, r.caPEM))
	if err := os.Mkdir(r.rootfs, 0o755); err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(map[string]any{
		"ociVersion": "1.2.0", "root": map[string]any{"path": "rootfs"}, "linux": map[string]any{"big": uint64(1<<64 - 1)},
		"process": map[string]any{"args": []string{"true"}, "env": env},
		"mounts":  []any{map[string]any{"destination": "/dev", "type": "tmpfs", "source": "tmpfs"}},
	})
	r.write(filepath.Join(r.bundle, "config.json"), config)
	return r
}

func (r *runcRig) write(path string, content []byte) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *runcRig) read(path string) string {
	r.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

func (r *runcRig) certs() string { return filepath.Join(r.rootfs, debianCerts) }

// command runs the wrapper before a runc that is the shell script; $ROOTFS and $BUNDLE are the container's.
func (r *runcRig) command(script string, args ...string) *exec.Cmd {
	r.t.Helper()
	bin := filepath.Join(r.t.TempDir(), "runc")
	r.write(bin, []byte("#!/bin/sh\n"+script+"\n"))
	if err := os.Chmod(bin, 0o755); err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestRuncHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "RUNC_HELPER="+bin, "RUNC_CA="+r.ca, "ROOTFS="+r.rootfs, "BUNDLE="+r.bundle)
	return cmd
}

func (r *runcRig) run(script string, args ...string) (string, int) {
	r.t.Helper()
	cmd := r.command(script, args...)
	out, _ := cmd.CombinedOutput()
	return string(out), cmd.ProcessState.ExitCode()
}

func (r *runcRig) config() (env []string, mounts map[string]string) {
	r.t.Helper()
	var c struct {
		Process struct{ Env []string }
		Mounts  []struct{ Destination, Source string }
	}
	if err := json.Unmarshal([]byte(r.read(filepath.Join(r.bundle, "config.json"))), &c); err != nil {
		r.t.Fatal(err)
	}
	mounts = map[string]string{}
	for _, m := range c.Mounts {
		mounts[m.Destination] = m.Source
	}
	return c.Process.Env, mounts
}

func TestParseRunc(t *testing.T) {
	for line, want := range map[string]runcCall{
		"--root /run/runc/moby --log /b/log.json --log-format json create --bundle /b --pid-file /p id": {"create", "/b", ""},
		"--log=/l --systemd-cgroup run --bundle=/b --keep id":                                           {"run", "/b", ""},
		"--root /r exec --process /tmp/p --detach --pid-file /p id":                                     {"exec", ".", "/tmp/p"},
		"--root create state id":  {"state", ".", ""},
		"--version":               {"", ".", ""},
		"--debug run -b":          {"run", ".", ""},
		"--log /l delete --force": {"delete", ".", ""},
	} {
		if got := parseRunc(strings.Fields(line)); got != want {
			t.Errorf("%s\n got %+v\nwant %+v", line, got, want)
		}
	}
}

func TestCreatedContainerTrustsTheCA(t *testing.T) {
	r := newRuncRig(t, "PATH=/bin", "PIP_CERT=/mine", "JAVA_TOOL_OPTIONS=-Xmx1g")
	r.write(r.certs(), r.rootPEM)
	out, code := r.run(`echo "$0 $@"; exit 3`, "--log", "/l", "create", "--bundle", r.bundle, "id")
	if code != 3 || !strings.HasSuffix(strings.TrimSpace(out), "--log /l create --bundle "+r.bundle+" id") {
		t.Fatalf("runc got %q, exit %d", out, code)
	}
	env, mounts := r.config()
	if strings.Contains(strings.Join(env, " "), "trustStoreType") {
		t.Error("the store's type would also apply to an application's own JKS store")
	}
	if want := []string{"PATH=/bin", "PIP_CERT=/mine", "JAVA_TOOL_OPTIONS=" + javaStore + " -Xmx1g"}; !slices.Equal(env[:3], want) {
		t.Errorf("the container's own environment became %q", env[:3])
	}
	for _, kv := range []string{"SSL_CERT_FILE=/dev/daiv-ca/ca.pem", "NODE_EXTRA_CA_CERTS=/dev/daiv-ca/egress.pem", "APT_CONFIG=/dev/daiv-ca/apt.conf"} {
		if !slices.Contains(env, kv) {
			t.Errorf("no %s in %q", kv, env)
		}
	}
	if len(mounts) != 2 || mounts[ContainerCADir] != r.ca {
		t.Errorf("mounts %v", mounts)
	}
	if !strings.Contains(r.read(filepath.Join(r.bundle, "config.json")), "18446744073709551615") {
		t.Error("the config lost a number's precision")
	}
	first := r.read(r.certs())
	if !strings.HasPrefix(first, string(r.rootPEM)) || !strings.Contains(first, string(bytes.TrimSpace(r.caPEM))) {
		t.Error("the image's bundle does not hold the CA")
	}
	r.run("true", "create", "--bundle", r.bundle, "id")
	if r.read(r.certs()) != first {
		t.Error("a restart added the CA again")
	}
}

func TestContainerKeepsTheCertificatesOnlyItsImageTrusts(t *testing.T) {
	r := newRuncRig(t)
	r.write(r.certs(), slices.Concat(r.rootPEM, r.ownPEM))
	r.run("true", "create", "--bundle", r.bundle, "id")
	_, mounts := r.config()
	merged := r.read(mounts[ContainerCADir+"/"+CABundleFile])
	for name, c := range map[string][]byte{"public": r.rootPEM, "egress": r.caPEM, "image": r.ownPEM} {
		if strings.Count(merged, string(c)) != 1 {
			t.Errorf("the %s certificate is there %d times", name, strings.Count(merged, string(c)))
		}
	}
}

func TestExecGetsTheVariables(t *testing.T) {
	r := newRuncRig(t)
	p := filepath.Join(t.TempDir(), "process.json")
	r.write(p, []byte(`{"args":["true"],"env":["CURL_CA_BUNDLE=/mine"]}`))
	r.run("true", "--root", "/r", "exec", "--process", p, "id")
	if got := r.read(p); !strings.Contains(got, `"CURL_CA_BUNDLE=/mine"`) || !strings.Contains(got, `"SSL_CERT_FILE=/dev/daiv-ca/ca.pem"`) {
		t.Errorf("process %s", got)
	}
}

func TestBuildStepLeavesNoCA(t *testing.T) {
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for name, tc := range map[string]struct {
		step string
		want func(r *runcRig) string
		kept bool
	}{
		"untouched": {`grep -c "daiv egress" "$ROOTFS/` + debianCerts + `"`, func(r *runcRig) string { return string(r.rootPEM) }, true},
		"appended":  {`echo more >> "$ROOTFS/` + debianCerts + `"`, func(r *runcRig) string { return string(r.rootPEM) + "more\n" }, false},
		"replaced":  {`rm "$ROOTFS/` + debianCerts + `"; echo new > "$ROOTFS/` + debianCerts + `"`, func(*runcRig) string { return "new\n" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRuncRig(t)
			r.write(r.certs(), r.rootPEM)
			if err := os.Chtimes(r.certs(), old, old); err != nil {
				t.Fatal(err)
			}
			if out, code := r.run(tc.step+"; exit 7", "run", "--bundle", r.bundle, "id"); code != 7 {
				t.Fatalf("exit %d: %s", code, out)
			}
			if got := r.read(r.certs()); got != tc.want(r) {
				t.Errorf("the step left %q", got)
			}
			st, err := os.Stat(r.certs())
			if err != nil {
				t.Fatal(err)
			}
			if st.ModTime().Equal(old) != tc.kept {
				t.Errorf("modification time %v", st.ModTime())
			}
		})
	}
	t.Run("removed", func(t *testing.T) {
		r := newRuncRig(t)
		r.write(r.certs(), r.rootPEM)
		if out, code := r.run(`rm "$ROOTFS/`+debianCerts+`"`, "run", "--bundle", r.bundle, "id"); code != 0 || strings.Contains(out, "stays") {
			t.Fatalf("exit %d: %s", code, out)
		}
	})
}

func TestBuildStepFindsApksBundleUnchanged(t *testing.T) {
	for _, db := range []string{"lib/apk/db/installed", "usr/lib/apk/db/installed"} {
		r := newRuncRig(t)
		r.write(r.certs(), slices.Concat(r.rootPEM, r.ownPEM))
		r.write(filepath.Join(r.rootfs, db), nil)
		r.run(`cp "$ROOTFS/`+debianCerts+`" "$BUNDLE/seen"`, "run", "--bundle", r.bundle, "id")
		if got := r.read(filepath.Join(r.bundle, "seen")); got != string(r.rootPEM)+string(r.ownPEM) {
			t.Errorf("%s: the step saw a changed bundle", db)
		}
		_, mounts := r.config()
		if merged := r.read(mounts[ContainerCADir+"/"+CABundleFile]); !strings.Contains(merged, string(r.caPEM)) || !strings.Contains(merged, string(r.ownPEM)) {
			t.Errorf("%s: the step's own bundle misses a certificate", db)
		}
		r.run("true", "create", "--bundle", r.bundle, "id")
		if !strings.Contains(r.read(r.certs()), "daiv egress CA") {
			t.Errorf("%s: a container's system bundle does not hold the CA", db)
		}
	}
}

func TestEngineTrustsTheCAItself(t *testing.T) {
	r := newRuncRig(t)
	r.write(r.certs(), r.rootPEM)
	for range 2 {
		if err := trustOwnSystem(r.rootfs, r.ca); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.read(r.certs()); strings.Count(got, string(bytes.TrimSpace(r.caPEM))) != 1 || !strings.HasPrefix(got, string(r.rootPEM)) {
		t.Errorf("bundle %q", got)
	}
	if err := trustOwnSystem(r.rootfs, t.TempDir()); err != nil {
		t.Errorf("an engine without egress: %v", err)
	}
}

func TestBuildStepIsSignalled(t *testing.T) {
	r := newRuncRig(t)
	r.write(r.certs(), r.rootPEM)
	cmd := r.command(`trap 'exit 9' TERM; touch "$BUNDLE/started"; while :; do sleep .05; done`, "run", "--bundle", r.bundle, "id")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(r.bundle, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the step did not start")
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 9 || r.read(r.certs()) != string(r.rootPEM) {
		t.Errorf("exit %d, bundle %q", code, r.read(r.certs()))
	}
}

func TestImageCannotPointTheCAOutside(t *testing.T) {
	r := newRuncRig(t)
	outside := filepath.Join(t.TempDir(), "victim")
	r.write(outside, []byte("safe"))
	if err := os.MkdirAll(filepath.Dir(r.certs()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, r.certs()); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(r.rootfs, "etc/ssl/cert.pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := r.run("true", "run", "--bundle", r.bundle, "id"); code != 0 || r.read(outside) != "safe" {
		t.Errorf("exit %d, %s; the file outside holds %q", code, out, r.read(outside))
	}
	if env, _ := r.config(); !slices.Contains(env, "SSL_CERT_FILE=/dev/daiv-ca/ca.pem") {
		t.Error("the container got no variables")
	}
}

func TestRuncStartsTheContainerWithoutCAFiles(t *testing.T) {
	r := newRuncRig(t)
	r.ca = filepath.Join(r.ca, "missing")
	before := r.read(filepath.Join(r.bundle, "config.json"))
	if out, code := r.run("echo started", "create", "--bundle", r.bundle, "id"); code != 0 || !strings.Contains(out, "started") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if r.read(filepath.Join(r.bundle, "config.json")) != before {
		t.Error("the config points at files that are not there")
	}
}

func TestInstallRunc(t *testing.T) {
	t.Setenv("PATH", "/bin")
	dir := filepath.Join(t.TempDir(), "bin")
	if err := installRunc(filepath.Join(t.TempDir(), "none"), dir); err != nil || os.Getenv("PATH") != "/bin" {
		t.Fatalf("an engine without egress got the wrapper: %v, PATH %s", err, os.Getenv("PATH"))
	}
	for range 2 {
		if err := installRunc(t.TempDir(), dir); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := exec.LookPath("runc")
	if err != nil || bin != filepath.Join(dir, "runc") || !IsRunc(bin) {
		t.Fatalf("runc is %q, %v", bin, err)
	}
	if got, err := nextRunc(); err == nil {
		t.Errorf("the wrapper would run itself or %q", got)
	}
}
