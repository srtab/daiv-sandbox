//go:build docker

package docker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/egress"
	"github.com/srtab/daiv-sandbox/internal/node"
)

const (
	engineImage = "docker:29-dind"
	// baseImage loads an image from the sandbox's own files, so the tests need no registry.
	baseImage = "tar -c -C / --exclude lib/apk bin lib etc/passwd usr/lib usr/bin/id usr/bin/nc | docker import - base >/dev/null && echo ok"
)

// engineRuntime is ENGINE_RUNTIME, a runsc registered with --net-raw, or plain runsc, whose engine has no DNS.
func engineRuntime(t *testing.T) (name string, dns bool) {
	t.Helper()
	name = "runsc"
	if r := os.Getenv("ENGINE_RUNTIME"); r != "" {
		name = r
	}
	command, args, err := testDriver.RuntimeCommand(testCtx(t), name)
	if err != nil {
		t.Fatal(err)
	}
	if command == "" {
		t.Skipf("runtime %s is not registered", name)
	}
	_, err = node.CheckEngineRuntime(name, command, args)
	return name, err == nil
}

type engineRig struct {
	t   *testing.T
	url string
}

func engineConfig(runtime string) node.Config {
	return node.Config{
		Node: testNode, Runtime: testRuntime, APIKey: "k", RunUID: 1000, RunGID: 1000, PidsLimit: 512, DefaultCpus: 2,
		AgentDelivery: node.DeliveryVolume, AgentVolume: agentVolume, LockWait: 30 * time.Second,
		LinkKeepAlive: 15 * time.Second, LinkWriteTimeout: 10 * time.Second, StopTimeout: 2 * time.Second,
		EngineRuntime: runtime, EngineImage: engineImage, EngineMemoryBytes: 2 << 30, EngineCpus: 2, EnginePidsLimit: 1024,
	}
}

func newEngineRig(t *testing.T, cfg node.Config, store *egress.Store, proxy *egress.Proxy) *engineRig {
	t.Helper()
	srv := httptest.NewServer(node.NewHandler(node.NewManager(cfg, testDriver, store, proxy), cfg))
	t.Cleanup(srv.Close)
	return &engineRig{t: t, url: srv.URL}
}

func (r *engineRig) do(ctx context.Context, method, path string, body, out any) int {
	r.t.Helper()
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, r.url+path, bytes.NewReader(b))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("X-API-Key", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && json.Unmarshal(raw, out) != nil {
		r.t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, raw)
	}
	return resp.StatusCode
}

func (r *engineRig) start(egress *api.EgressConfigRequest) string {
	r.t.Helper()
	var s api.StartSessionResponse
	if code := r.do(testCtx(r.t), "POST", "/session/", api.StartSessionRequest{BaseImage: engineImage, Docker: true, Egress: egress}, &s); code != 200 {
		r.t.Fatalf("start = %d", code)
	}
	r.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		r.do(ctx, "DELETE", "/session/"+s.SessionID+"/?force=true", nil, nil)
	})
	return s.SessionID
}

func (r *engineRig) sh(id, command string) (string, int) {
	r.t.Helper()
	timeout := 60
	began := time.Now()
	defer func() { r.t.Logf("%6.2fs  %.60s", time.Since(began).Seconds(), command) }()
	var out api.RunResponse
	code := r.do(testCtx(r.t), "POST", "/session/"+id+"/", api.RunRequest{Commands: []string{command}, Timeout: &timeout}, &out)
	if code != 200 || len(out.Results) != 1 {
		r.t.Fatalf("run = %d %+v", code, out)
	}
	return out.Results[0].Output, out.Results[0].ExitCode
}

func (r *engineRig) want(id, command, output string) {
	r.t.Helper()
	if out, code := r.sh(id, command); code != 0 || !strings.HasSuffix(strings.TrimSpace(out), output) {
		r.t.Errorf("%s\nexit %d: %s\nwant it to end with %q", command, code, out, output)
	}
}

func TestEngineRunsContainers(t *testing.T) {
	runtime, dns := engineRuntime(t)
	r := newEngineRig(t, engineConfig(runtime), nil, nil)
	id := r.start(nil)

	r.want(id, "id -u; docker info -f '{{.ServerVersion}}' | cut -d. -f1", "29")
	r.want(id, baseImage, "ok")
	r.want(id, "docker run --rm base /bin/echo hello", "hello")
	r.want(id, "echo shared > /workspace/repo/f; docker run --rm -v /workspace/repo:/r base /bin/cat /r/f", "shared")
	r.want(id, `cd /workspace/tmp && printf 'FROM base\nRUN /bin/echo built > /x\nCMD ["/bin/cat","/x"]\n' > Dockerfile && docker build -q -t t . >/dev/null && docker run --rm t`, "built")
	r.want(id, "docker run --rm --user 999:999 base /usr/bin/id -u", "999")
	r.want(id, "echo piped | docker run --rm -i base /bin/cat", "piped")

	const serve = `/bin/sh -c 'while :; do echo served | nc -l -p 80; done'`
	r.want(id, "docker run -d --name web -p 8085:80 base "+serve+" >/dev/null; for i in $(seq 50); do nc -w 2 127.0.0.1 8085 </dev/null | grep served && exit; sleep .1; done; exit 1", "served")
	r.want(id, "for p in 8101 8102 8103 8104 8105; do docker run -d -p $p:80 base /bin/sleep 60 >/dev/null; nc -w 1 127.0.0.1 $p </dev/null || exit 1; done; echo open", "open")
	r.want(id, "nc -l -p 8200 >/dev/null 2>&1 & docker run --rm -p 8200:80 base /bin/true 2>&1 | grep -o 'address already in use'; docker ps -aq -f name=web -f status=created", "address already in use")
	r.want(id, "docker network create --internal in1 >/dev/null; docker run -d --name late --network in1 -p 8090:80 base /bin/sleep 60 >/dev/null; docker network connect bridge late; nc -w 1 127.0.0.1 8090 </dev/null && echo open", "open")
	r.want(id, "docker rm -f web >/dev/null; sleep 1; nc -w 1 127.0.0.1 8085 </dev/null || echo closed", "closed")

	t.Run("service names", func(t *testing.T) {
		if !dns {
			t.Skipf("runtime %s has no --net-raw; set ENGINE_RUNTIME to one that has", runtime)
		}
		r.want(id, "docker network create n >/dev/null; docker run -d --name svc --network n base "+serve+" >/dev/null; for i in $(seq 20); do docker run --rm --network n base /bin/sh -c 'nc -w 2 svc 80 </dev/null' | grep served && exit; sleep .2; done; exit 1", "served")
	})
}

// TestEngineSeesWorkspaceChanges has the engine cache each file before the sandbox changes it.
func TestEngineSeesWorkspaceChanges(t *testing.T) {
	runtime, _ := engineRuntime(t)
	r := newEngineRig(t, engineConfig(runtime), nil, nil)
	id := r.start(nil)
	r.want(id, baseImage, "ok")
	const inEngine = "docker run --rm -v /workspace/repo:/r base /bin/sh -c "

	r.want(id, "cd /workspace/repo; mkdir d; echo old >f; echo x >gone; echo m >moved; "+inEngine+"'cd /r; cat f gone moved; ls . d; cat new; true'", "")
	r.want(id, "cd /workspace/repo; echo longer-than-before >f; rm gone; mv moved d/; echo n >new; echo n >d/n; "+
		inEngine+"'cd /r; cat f new; echo $(ls) / $(ls d)' | tr '\\n' ' '", "longer-than-before n d f new / moved n")
	r.want(id, "cd /workspace/repo; cat f new; ls d; "+
		inEngine+"'cd /r; echo from-the-engine-now >f; rm new; echo e >d/e'; cat f; echo $(ls) / $(ls d)", "from-the-engine-now\nd f / e moved n")
}

func TestEngineSurvivesASessionRestart(t *testing.T) {
	runtime, _ := engineRuntime(t)
	r := newEngineRig(t, engineConfig(runtime), nil, nil)
	id := r.start(nil)
	r.want(id, baseImage, "ok")
	if code := r.do(testCtx(t), "DELETE", "/session/"+id+"/", nil, nil); code != 204 {
		t.Fatalf("close = %d", code)
	}
	if st, err := testDriver.FindEngine(testCtx(t), testNode, id); err != nil || st.Running {
		t.Fatalf("engine after close = %+v, %v", st, err)
	}
	r.want(id, "docker run --rm base /bin/echo again", "again")
}

// newEgressEngineRig sends every destination to one plain HTTP upstream.
func newEgressEngineRig(t *testing.T) *engineRig {
	t.Helper()
	runtime, _ := engineRuntime(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, "upstream saw "+req.Header.Get("X-Token"))
	}))
	t.Cleanup(upstream.Close)
	certPEM, keyPEM := testCA(t)
	cfg := engineConfig(runtime)
	dir := t.TempDir()
	cfg.CACertFile, cfg.CAKeyFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	for name, content := range map[string][]byte{cfg.CACertFile: certPEM, cfg.CAKeyFile: keyPEM} {
		if err := os.WriteFile(name, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := egress.OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, _ string, _ bool) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}
	proxy, err := egress.NewProxy(store, certPEM, keyPEM, dial, nil)
	if err != nil {
		t.Fatal(err)
	}
	return newEngineRig(t, cfg, store, proxy)
}

func TestEngineEgressFollowsThePolicy(t *testing.T) {
	r := newEgressEngineRig(t)
	inject := "tok"
	id := r.start(&api.EgressConfigRequest{
		Policy: api.EgressPolicy{Default: "deny", Intercept: "credentialed", Rules: []api.EgressRule{
			{Host: "allowed.test", Methods: []string{"*"}, Inject: &inject}}},
		Secrets: map[string]api.EgressSecret{"tok": {Header: "X-Token", Value: "s3cret"}},
	})
	r.want(id, baseImage, "ok")
	r.want(id, "docker run --rm base /bin/busybox wget -qO- http://allowed.test/", "upstream saw s3cret")
	r.want(id, "(docker run --rm base /bin/busybox wget -qO- http://denied.test/ 2>&1 || true) | grep -c 403", "1")
	r.want(id, "docker run --rm --network none base /bin/busybox wget -T 3 -qO- http://allowed.test/ 2>/dev/null || echo cut off", "cut off")
	r.want(id, "docker run --rm base /bin/sh -c 'unset http_proxy HTTP_PROXY; /bin/busybox wget -T 3 -qO- http://1.1.1.1/' 2>/dev/null || echo no route", "no route")
	r.want(id, "docker inspect base | grep -c s3cret || true", "0")
}

func TestEngineContainersTrustTheEgressCA(t *testing.T) {
	r := newEgressEngineRig(t)
	id := r.start(&api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "all"}})
	r.want(id, `mkdir -p /workspace/tmp/b && cd /workspace/tmp/b && cat > probe <<'X'
#!/bin/sh
openssl s_client -proxy 172.17.0.1:3128 -connect allowed.test:443 -verify_return_error "$@" </dev/null 2>&1 | grep -q 'Verify return code: 0' && echo trusted
X
chmod 755 probe && sed '/END/q' /etc/ssl/certs/ca-certificates.crt > roots && tar -c -C / --exclude lib/apk bin lib usr/lib usr/bin | docker import - raw >/dev/null &&
	printf 'FROM raw\nCOPY probe roots /\nRUN mkdir -p /etc/ssl/certs && cp /roots /etc/ssl/certs/ca-certificates.crt && ln -s certs/ca-certificates.crt /etc/ssl/cert.pem\n' | docker build -q -t tls -f - . >/dev/null && echo ok`, "ok")
	r.want(id, "docker run --rm tls /probe", "trusted")
	r.want(id, "docker run --rm --user 999 --read-only tls /bin/sh -c 'unset SSL_CERT_FILE; /probe'", "trusted")
	r.want(id, "docker run --rm tls /probe -CAfile /roots -no-CApath -no-CAstore || echo refused", "refused")
	r.want(id, "docker run -d --name long tls /bin/sleep 600 >/dev/null; docker exec long /probe", "trusted")
	r.want(id, "docker restart -t 0 long >/dev/null; docker exec long /bin/grep -c 'daiv egress CA' /etc/ssl/certs/ca-certificates.crt", "2")
	r.want(id, "docker run --rm -e SSL_CERT_FILE=/mine tls /bin/sh -c 'echo $SSL_CERT_FILE'", "/mine")

	r.want(id, `printf 'FROM tls\nRUN unset SSL_CERT_FILE; /probe\nRUN /probe && touch /done\n' > Dockerfile && docker build -q -t built . >/dev/null && echo built`, "built")
	r.want(id, "docker build --progress=plain . 2>&1 | grep -c CACHED", "2")
	r.want(id, "docker create --name new built /probe >/dev/null && docker cp new:/etc/ssl/certs/ca-certificates.crt - | tar -xO | cmp - /workspace/tmp/b/roots && echo same", "same")
	r.want(id, "(docker export new | tar -t; docker inspect built; docker history --no-trunc built) > all; grep -q '^done' all && grep -c daiv all || true", "0")
	r.want(id, `printf 'FROM tls\nADD https://allowed.test/x.git /x\n' | docker build - > git 2>&1; grep -q 'unable to access' git && ! grep -i certificate git && echo verified`, "verified")
	r.want(id, `printf 'FROM tls\nRUN exit 7\n' | docker build - > failed 2>&1; grep -c 'exit code: 7' failed >/dev/null && echo kept`, "kept")
}

func testCA(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "engine test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestEngineIsIsolatedAndRemoved(t *testing.T) {
	runtime, _ := engineRuntime(t)
	r := newEngineRig(t, engineConfig(runtime), nil, nil)
	id := r.start(nil)
	ctx := testCtx(t)
	st, err := testDriver.FindEngine(ctx, testNode, id)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := testDriver.c.ContainerInspect(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hc := ins.HostConfig; hc.NetworkMode != "none" || hc.Privileged || hc.Runtime != runtime || len(hc.Binds) != 0 ||
		hc.Memory != 2<<30 || hc.MemorySwap != 2<<30 || hc.PidsLimit == nil || *hc.PidsLimit != runscHostPids(1024) {
		t.Errorf("engine host config %+v", hc)
	}
	var volumes []string
	for _, m := range ins.Mounts {
		if m.Type != "volume" {
			t.Errorf("mount %+v is not a volume", m)
		}
		if m.Name != agentVolume {
			volumes = append(volumes, m.Name)
		}
	}
	if out, _ := r.sh(id, "grep CapEff /proc/self/status; ls /var/run/docker.sock 2>&1"); !strings.Contains(out, "0000000000000000") {
		t.Errorf("the sandbox gained capabilities: %s", out)
	}

	if code := r.do(ctx, "DELETE", "/session/"+id+"/?force=true", nil, nil); code != 204 {
		t.Fatalf("remove = %d", code)
	}
	if _, err := testDriver.FindEngine(ctx, testNode, id); !errors.Is(err, driver.ErrNotFound) {
		t.Errorf("the engine outlived its session: %v", err)
	}
	for _, v := range volumes {
		if _, err := testDriver.c.VolumeInspect(ctx, v); err == nil {
			t.Errorf("volume %s outlived the session", v)
		}
	}
}

func sweepEngines(ctx context.Context) {
	refs, _ := testDriver.ListEngines(ctx, testNode)
	for _, e := range refs {
		_ = testDriver.RemoveEngine(ctx, e.ID)
	}
}
