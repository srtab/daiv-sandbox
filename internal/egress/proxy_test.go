package egress

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const forbiddenText = "egress: destination not allowed\n"

type pki struct {
	certPEM, keyPEM []byte
	cert            *x509.Certificate
	key             *ecdsa.PrivateKey
}

func pemBlock(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newCA(t *testing.T, name string) *pki {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &pki{certPEM: pemBlock("CERTIFICATE", der), keyPEM: pemBlock("EC PRIVATE KEY", keyDER), cert: cert, key: key}
}

func (ca *pki) serverCert(t *testing.T) tls.Certificate {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "upstream"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, DNSNames: []string{"localhost", "mixed.test"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

type testEnv struct {
	t       *testing.T
	store   *Store
	proxy   *Proxy
	proxyCA *pki
	upCA    *pki

	mu     sync.Mutex
	dialed []string
	named  []bool // one entry per dialed
	routes map[string]string
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	e := &testEnv{t: t, proxyCA: newCA(t, "proxy-ca"), upCA: newCA(t, "upstream-ca"), routes: map[string]string{}}
	store, err := OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProxy(store, e.proxyCA.certPEM, e.proxyCA.keyPEM, e.dial, e.upCA.certPEM)
	if err != nil {
		t.Fatal(err)
	}
	e.store, e.proxy = store, p
	return e
}

func (e *testEnv) dial(ctx context.Context, hostport string, named bool) (net.Conn, error) {
	e.mu.Lock()
	e.dialed = append(e.dialed, hostport)
	e.named = append(e.named, named)
	addr, ok := e.routes[hostport]
	e.mu.Unlock()
	if !ok {
		if host, _, _ := net.SplitHostPort(hostport); host != "127.0.0.1" {
			return nil, fmt.Errorf("test dialer: %s is not routable", hostport)
		}
		addr = hostport
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (e *testEnv) dials() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.dialed)
}

func (e *testEnv) namedDials() []bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.named)
}

func (e *testEnv) route(hostport, addr string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.routes[hostport] = addr
}

func (e *testEnv) set(session string, cfg api.EgressConfigRequest) {
	e.t.Helper()
	if err := e.store.Set(session, cfg); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) client(session string, trustUpstream bool) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(e.proxyCA.cert)
	if trustUpstream {
		pool.AddCert(e.upCA.cert)
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "egress.invalid:3128"}),
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			a, b := net.Pipe()
			go e.proxy.ServeConn(context.Background(), session, b)
			return a, nil
		},
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}
	e.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

type rawConn struct {
	net.Conn
	br     *bufio.Reader
	served <-chan struct{}
}

func (e *testEnv) open(session string) *rawConn {
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() {
		e.proxy.ServeConn(context.Background(), session, b)
		close(done)
	}()
	e.t.Cleanup(func() {
		a.Close()
		<-done
	})
	a.SetDeadline(time.Now().Add(10 * time.Second))
	return &rawConn{Conn: a, br: bufio.NewReader(a), served: done}
}

func (c *rawConn) roundTrip(t *testing.T, request string) (*http.Response, string) {
	t.Helper()
	go c.Write([]byte(request))
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusOK && strings.HasPrefix(request, "CONNECT ") {
		return resp, ""
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func (e *testEnv) raw(session, request string) (*http.Response, string) {
	e.t.Helper()
	return e.open(session).roundTrip(e.t, request)
}

type seen struct {
	method, uri, host string
	auth              []string
}

type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []seen
}

func (u *upstream) requests() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.reqs)
}

func (u *upstream) hostport() string { return u.Listener.Addr().String() }

func (e *testEnv) upstream(useTLS bool, h http.HandlerFunc) *upstream {
	u := &upstream{}
	u.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.reqs = append(u.reqs, seen{r.Method, r.RequestURI, r.Host, r.Header.Values("Authorization")})
		u.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		io.WriteString(w, "ok")
	}))
	if useTLS {
		u.TLS = &tls.Config{Certificates: []tls.Certificate{e.upCA.serverCert(e.t)}}
		u.StartTLS()
	} else {
		u.Start()
	}
	e.t.Cleanup(u.Close)
	return u
}

func do(t *testing.T, c *http.Client, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func newRequest(t *testing.T, method, target string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func wantForbidden(t *testing.T, resp *http.Response, body string) {
	t.Helper()
	if resp.StatusCode != http.StatusForbidden || body != forbiddenText {
		t.Fatalf("got %d %q, want 403 %q", resp.StatusCode, body, forbiddenText)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("Content-Type = %q, want text/plain", ct)
	}
}

func TestInjectsToken(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	req := newRequest(t, "GET", up.URL+"/g/app.git/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer client")
	req.Header["authorization"] = []string{"Bearer lower"}
	resp, body := do(t, e.client("s", false), req)
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if issuer := resp.TLS.PeerCertificates[0].Issuer.CommonName; issuer != "proxy-ca" {
		t.Fatalf("leaf issued by %q, want the proxy CA", issuer)
	}
	got := up.requests()
	if len(got) != 1 || !slices.Equal(got[0].auth, []string{"Bearer A"}) {
		t.Fatalf("upstream saw %+v, want exactly Authorization: Bearer A", got)
	}
	if got[0].uri != "/g/app.git/info/refs?service=git-upload-pack" {
		t.Fatalf("upstream request-target = %q", got[0].uri)
	}
}

func TestConnectDenied(t *testing.T) {
	e := newEnv(t)
	e.set("s", injectConfig("127.0.0.1", "A"))
	resp, body := e.raw("s", "CONNECT evil.example:443 HTTP/1.1\r\nHost: evil.example:443\r\n\r\n")
	wantForbidden(t, resp, body)
	if d := e.dials(); len(d) != 0 {
		t.Fatalf("denied CONNECT dialed %v", d)
	}
}

func TestMethodDenied(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{
		Default: "deny", Rules: []api.EgressRule{{Host: "127.0.0.1", Methods: []string{"GET"}}},
	}})
	c := e.client("s", false)
	if resp, _ := do(t, c, newRequest(t, "GET", up.URL+"/x", nil)); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d, want 200", resp.StatusCode)
	}
	resp, body := do(t, c, newRequest(t, "POST", up.URL+"/x", strings.NewReader("payload")))
	wantForbidden(t, resp, body)
	got := up.requests()
	if len(got) != 1 || got[0].method != "GET" {
		t.Fatalf("upstream saw %+v, want only the GET", got)
	}
}

func TestCaseFoldedConnectNotForwarded(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	plain := e.upstream(false, nil)
	cfg := injectConfig("127.0.0.1", "A")
	cfg.Policy.Rules[0].Methods = []string{"GET"}
	e.set("s", cfg)
	c := e.client("s", false)
	for _, method := range []string{"connect", "Connect"} {
		if resp, body := do(t, c, newRequest(t, method, up.URL+"/x", nil)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s inside a tunnel = %d %q, want 400", method, resp.StatusCode, body)
		}
		req := method + " http://" + plain.hostport() + "/x HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"
		if resp, body := e.raw("s", req); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("absolute-form %s = %d %q, want 400", method, resp.StatusCode, body)
		}
	}
	if got := append(up.requests(), plain.requests()...); len(got) != 0 {
		t.Fatalf("upstream saw %+v", got)
	}
}

func TestHostHeaderMismatch(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.client("s", false)
	for _, host := range []string{"other.example", "127.0.0.1.evil", "[::1]", "127.0.0.1:443:1", "127.0.0.1:"} {
		req := newRequest(t, "GET", up.URL+"/x", nil)
		req.Host = host
		resp, body := do(t, c, req)
		wantForbidden(t, resp, body)
	}
	tunnel := e.open("s")
	if resp, _ := tunnel.roundTrip(t, "CONNECT 127.0.0.1:1 HTTP/1.1\r\n\r\n"); resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT = %d", resp.StatusCode)
	}
	resp, body := tunnel.roundTrip(t, "GET http://other.example/x HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	wantForbidden(t, resp, body)
	if d := e.dials(); len(d) != 0 {
		t.Fatalf("Host mismatch contacted upstream: %v", d)
	}
	for _, host := range []string{"127.0.0.1", "127.0.0.1:1", up.hostport()} {
		req := newRequest(t, "GET", up.URL+"/x", nil)
		req.Host = host
		if resp, _ := do(t, c, req); resp.StatusCode != http.StatusOK {
			t.Fatalf("Host %q = %d, want 200 (port is ignored)", host, resp.StatusCode)
		}
	}
	for _, r := range up.requests() {
		if !slices.Equal(r.auth, []string{"Bearer A"}) || !strings.HasPrefix(r.host, "127.0.0.1") {
			t.Fatalf("upstream saw %+v", r)
		}
	}
	if n := len(up.requests()); n != 3 {
		t.Fatalf("upstream saw %d requests, want 3", n)
	}
}

func TestHostHeaderMismatchWithoutInject(t *testing.T) {
	const connect = "CONNECT 127.0.0.1:80 HTTP/1.1\r\n\r\n"
	for name, policy := range map[string]api.EgressPolicy{
		"intercept all": {Default: "deny", Intercept: "all", Rules: []api.EgressRule{{Host: "127.0.0.1"}}},
		"methods rule": {Default: "deny", Intercept: "credentialed", Rules: []api.EgressRule{
			{Host: "127.0.0.1", Methods: []string{"GET", "POST"}},
		}},
		"default allow": {Default: "allow", Intercept: "all"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			plain := e.upstream(false, nil)
			secure := e.upstream(true, nil)
			e.route("127.0.0.1:80", plain.hostport())
			e.set("s", api.EgressConfigRequest{Policy: policy})
			c := e.client("s", false)

			for _, request := range []string{
				"POST /x HTTP/1.1\r\nHost: 192.0.2.1\r\nContent-Length: 2\r\n\r\nhi",
				"GET /x HTTP/1.1\r\nHost: 192.0.2.1:\r\n\r\n",
				"GET /x HTTP/1.1\r\nHost: 192.0.2.1:80\r\n\r\n",
				"GET /x HTTP/1.1\r\nHost: 127.0.0.1:80:\r\n\r\n",
				"GET /x HTTP/1.1\r\nHost: :\r\n\r\n",
				"GET http://192.0.2.1/x HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n",
			} {
				tunnel := e.open("s")
				if resp, _ := tunnel.roundTrip(t, connect); resp.StatusCode != http.StatusOK {
					t.Fatalf("CONNECT = %d", resp.StatusCode)
				}
				resp, body := tunnel.roundTrip(t, request)
				wantForbidden(t, resp, body)
			}
			req := newRequest(t, "GET", secure.URL+"/x", nil)
			req.Host = "192.0.2.1"
			resp, body := do(t, c, req)
			wantForbidden(t, resp, body)
			if d := e.dials(); len(d) != 0 {
				t.Fatalf("Host mismatch contacted upstream: %v", d)
			}

			for _, request := range []string{
				"GET /x HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n",
				"GET /x HTTP/1.1\r\nHost: 127.0.0.1:\r\n\r\n",
				"GET /x HTTP/1.1\r\nHost: 127.0.0.1:8080\r\n\r\n",
				"GET /x HTTP/1.1\r\nHost: 127.0.0.1:000080\r\n\r\n",
				"GET /x HTTP/1.1\r\n\r\n",
			} {
				tunnel := e.open("s")
				tunnel.roundTrip(t, connect)
				if resp, body := tunnel.roundTrip(t, request); resp.StatusCode != http.StatusOK {
					t.Fatalf("%q = %d %q, want 200", request, resp.StatusCode, body)
				}
			}
			if resp, body := e.raw("s", "GET http://127.0.0.1:/x HTTP/1.1\r\nHost: 127.0.0.1:\r\n\r\n"); resp.StatusCode != http.StatusOK {
				t.Fatalf("absolute-form with an empty port = %d %q, want 200", resp.StatusCode, body)
			}
			if resp, body := do(t, c, newRequest(t, "GET", secure.URL+"/x", nil)); resp.StatusCode != http.StatusOK {
				t.Fatalf("matching Host over TLS = %d %q, want 200", resp.StatusCode, body)
			}
		})
	}
}

func TestUnverifiableUpstreamBadGateway(t *testing.T) {
	e := newEnv(t)
	rogue := newCA(t, "rogue-ca")
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("an unverified upstream received %s %s", r.Method, r.URL)
	}))
	up.TLS = &tls.Config{Certificates: []tls.Certificate{rogue.serverCert(t)}}
	up.StartTLS()
	t.Cleanup(up.Close)
	e.set("s", injectConfig("127.0.0.1", "A"))
	resp, body := do(t, e.client("s", false), newRequest(t, "GET", up.URL+"/x", nil))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got %d %q, want 502", resp.StatusCode, body)
	}
}

func TestHopByHopHeadersStripped(t *testing.T) {
	e := newEnv(t)
	received := make(chan http.Header, 1)
	up := e.upstream(false, func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		w.Header().Set("Connection", "X-Resp-Hop")
		w.Header().Set("X-Resp-Hop", "1")
		w.Header().Set("Proxy-Authenticate", "Basic")
		w.Header().Set("X-Resp-Kept", "1")
		io.WriteString(w, "ok")
	})
	e.set("s", injectConfig("127.0.0.1", "A"))
	resp, body := e.raw("s", "GET "+up.URL+"/x HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: X-Hop\r\nX-Hop: 1\r\n"+
		"Keep-Alive: timeout=5\r\nProxy-Authorization: Basic Zm9v\r\nProxy-Connection: keep-alive\r\nTE: trailers\r\n"+
		"Upgrade: websocket\r\nX-Kept: 1\r\n\r\n")
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	got := <-received
	for _, name := range []string{"Connection", "X-Hop", "Keep-Alive", "Proxy-Authorization", "Proxy-Connection", "Te", "Upgrade"} {
		if _, ok := got[name]; ok {
			t.Errorf("upstream received hop-by-hop %s: %v", name, got)
		}
	}
	if got.Get("X-Kept") != "1" || got.Get("Authorization") != "Bearer A" {
		t.Errorf("upstream lost end-to-end headers: %v", got)
	}
	for _, name := range []string{"X-Resp-Hop", "Proxy-Authenticate"} {
		if _, ok := resp.Header[name]; ok {
			t.Errorf("client received hop-by-hop %s: %v", name, resp.Header)
		}
	}
	if resp.Header.Get("X-Resp-Kept") != "1" {
		t.Errorf("client lost end-to-end headers: %v", resp.Header)
	}
}

func TestPassthroughNotIntercepted(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{
		Default: "deny", Intercept: "credentialed", Rules: []api.EgressRule{{Host: "127.0.0.1"}},
	}})
	resp, body := do(t, e.client("s", true), newRequest(t, "GET", up.URL+"/", nil))
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if !slices.Equal(resp.TLS.PeerCertificates[0].Raw, up.TLS.Certificates[0].Certificate[0]) {
		t.Fatalf("client saw a certificate issued by %q, want the upstream's own",
			resp.TLS.PeerCertificates[0].Issuer.CommonName)
	}
}

func TestPlainHTTP(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(false, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	req := newRequest(t, "GET", up.URL+"/plain?q=1", nil)
	req.Header.Set("Authorization", "Bearer client")
	resp, body := do(t, e.client("s", false), req)
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}

	c := e.open("s")
	if resp, _ := c.roundTrip(t, "CONNECT "+up.hostport()+" HTTP/1.1\r\n\r\n"); resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT = %d", resp.StatusCode)
	}
	resp, body = c.roundTrip(t, "POST /inside HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 2\r\n\r\nhi")
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("plain HTTP inside a tunnel: %d %q", resp.StatusCode, body)
	}

	got := up.requests()
	if len(got) != 2 {
		t.Fatalf("upstream saw %d requests, want 2", len(got))
	}
	for i, want := range []string{"/plain?q=1", "/inside"} {
		if got[i].uri != want || !slices.Equal(got[i].auth, []string{"Bearer A"}) {
			t.Fatalf("upstream request %d = %+v, want origin-form %q with Bearer A", i, got[i], want)
		}
	}
}

type patternReader struct{ n, size int64 }

func (r *patternReader) Read(p []byte) (int, error) {
	if r.n >= r.size {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), r.size-r.n)]
	for i := range p {
		p[i] = byte((r.n + int64(i)) * 7 >> 3)
	}
	r.n += int64(len(p))
	return len(p), nil
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

type heapProbe struct {
	r       io.Reader
	n, size int64
	peak    *atomic.Uint64
}

func (h *heapProbe) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	for _, mark := range []int64{h.size / 4, h.size / 2, 3 * h.size / 4} {
		if h.n < mark && h.n+int64(n) >= mark {
			if v := liveHeap(); v > h.peak.Load() {
				h.peak.Store(v)
			}
		}
	}
	h.n += int64(n)
	return n, err
}

func TestStreamsLargeBody(t *testing.T) {
	const size = 50 << 20
	sum := sha256.New()
	io.Copy(sum, &patternReader{size: size})
	wantSum := fmt.Sprintf("%x", sum.Sum(nil))

	e := newEnv(t)
	var upPeak, downPeak atomic.Uint64
	up := e.upstream(true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/up":
			h := sha256.New()
			n, err := io.Copy(h, &heapProbe{r: r.Body, size: size, peak: &upPeak})
			if err != nil || n != size {
				http.Error(w, fmt.Sprintf("received %d bytes: %v", n, err), http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, "%x", h.Sum(nil))
		case "/down":
			io.Copy(w, &patternReader{size: size})
		}
	})
	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.client("s", false)
	do(t, c, newRequest(t, "GET", up.URL+"/warm", nil))
	base := liveHeap()

	req := newRequest(t, "POST", up.URL+"/up", &patternReader{size: size})
	req.ContentLength = size
	if resp, body := do(t, c, req); resp.StatusCode != http.StatusOK || body != wantSum {
		t.Fatalf("upload: %d %q, want sha256 %s", resp.StatusCode, body, wantSum)
	}

	resp, err := c.Get(up.URL + "/down")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	n, err := io.Copy(h, &heapProbe{r: resp.Body, size: size, peak: &downPeak})
	resp.Body.Close()
	if err != nil || n != size || fmt.Sprintf("%x", h.Sum(nil)) != wantSum {
		t.Fatalf("download: %d bytes, err %v, chunked=%v", n, err, slices.Contains(resp.TransferEncoding, "chunked"))
	}

	for name, peak := range map[string]uint64{"upload": upPeak.Load(), "download": downPeak.Load()} {
		growth := int64(peak) - int64(base)
		t.Logf("%s: live heap mid-transfer grew by %d KiB", name, growth>>10)
		if peak == 0 || growth > 16<<20 {
			t.Fatalf("%s: live heap grew by %d bytes mid-transfer, want < 16 MiB", name, growth)
		}
	}
}

func TestSessionsIsolated(t *testing.T) {
	const perSession = 200
	e := newEnv(t)
	var inflight, maxInflight atomic.Int64
	up := e.upstream(true, func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for m := maxInflight.Load(); n > m && !maxInflight.CompareAndSwap(m, n); m = maxInflight.Load() {
		}
		time.Sleep(5 * time.Millisecond)
	})
	clients := map[string]*http.Client{}
	for _, s := range []string{"A", "B"} {
		e.set(s, injectConfig("127.0.0.1", s))
		clients[s] = e.client(s, false)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for s, c := range clients {
		spoof := map[string]string{"A": "B", "B": "A"}[s]
		for i := range perSession {
			wg.Go(func() {
				<-start
				req, _ := http.NewRequest("GET", fmt.Sprintf("%s/%s/%d", up.URL, s, i), nil)
				req.Header.Set("Authorization", "Bearer "+spoof)
				resp, err := c.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("%s/%d: status %d", s, i, resp.StatusCode)
				}
			})
		}
	}
	close(start)
	wg.Wait()

	got := up.requests()
	if len(got) != 2*perSession {
		t.Fatalf("upstream saw %d requests, want %d", len(got), 2*perSession)
	}
	for _, r := range got {
		session := strings.Split(r.uri, "/")[1]
		if !slices.Equal(r.auth, []string{"Bearer " + session}) {
			t.Fatalf("request %s carried %v, want only its own session's token", r.uri, r.auth)
		}
	}
	t.Logf("max concurrent upstream requests: %d", maxInflight.Load())
	if maxInflight.Load() < 2 {
		t.Fatal("requests never overlapped")
	}
}

func TestErrorFailsClosed(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	plainGet := "GET http://" + up.hostport() + "/ HTTP/1.1\r\nHost: " + up.hostport() + "\r\n\r\n"
	connect := "CONNECT " + up.hostport() + " HTTP/1.1\r\n\r\n"

	for _, request := range []string{connect, plainGet} {
		resp, body := e.raw("unknown", request)
		wantForbidden(t, resp, body)
	}

	broken := map[string]storeEntry{"panics": {}}
	e.store.m.Store(&broken)
	resp, body := e.raw("panics", connect)
	wantForbidden(t, resp, body)
	if d := e.dials(); len(d) != 0 {
		t.Fatalf("failed-closed requests dialed %v", d)
	}

	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.client("s", false)
	if resp, _ := do(t, c, newRequest(t, "GET", up.URL+"/first", nil)); resp.StatusCode != http.StatusOK {
		t.Fatalf("first request = %d", resp.StatusCode)
	}
	if err := e.store.Delete("s"); err != nil {
		t.Fatal(err)
	}
	resp, body = do(t, c, newRequest(t, "GET", up.URL+"/second", nil))
	wantForbidden(t, resp, body)
	if got := up.requests(); len(got) != 1 {
		t.Fatalf("upstream saw %+v, want only the first request", got)
	}
}

func TestHostileHostDenied(t *testing.T) {
	e := newEnv(t)
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "credentialed"}})
	longest := strings.Repeat("a", 250) + ".io"
	for _, request := range []string{
		"CONNECT İ.example:443 HTTP/1.1\r\n\r\n",
		"CONNECT " + longest + "a:443 HTTP/1.1\r\n\r\n",
		"CONNECT [fe80::1%25eth0]:443 HTTP/1.1\r\n\r\n",
		"GET http://İ.example/ HTTP/1.1\r\n\r\n",
		"GET http://" + longest + "a/ HTTP/1.1\r\n\r\n",
	} {
		resp, body := e.raw("s", request)
		wantForbidden(t, resp, body)
	}
	for _, request := range []string{
		"CONNECT exa%6dple.com:443 HTTP/1.1\r\n\r\n",
		"CONNECT 127.0.0.1\x00.evil:443 HTTP/1.1\r\n\r\n",
		"CONNECT example.com HTTP/1.1\r\n\r\n",
		"GET /origin-form HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"GET http://example.com:0/ HTTP/1.1\r\n\r\n",
	} {
		if resp, _ := e.raw("s", request); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%q = %d, want 400", request, resp.StatusCode)
		}
	}
	if d := e.dials(); len(d) != 0 {
		t.Fatalf("hostile hosts dialed: %v", d)
	}
	resp, _ := e.raw("s", "CONNECT "+longest+":443 HTTP/1.1\r\n\r\n")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("253-byte host = %d, want 502 from the test dialer", resp.StatusCode)
	}
	if d := e.dials(); !slices.Equal(d, []string{longest + ":443"}) {
		t.Fatalf("dialed %v", d)
	}
}

func TestDialsEvaluatedHost(t *testing.T) {
	e := newEnv(t)
	plain := e.upstream(false, nil)
	secure := e.upstream(true, nil)
	e.route("Upstream.Test:8080", plain.hostport())
	e.route("MiXeD.Test:443", secure.hostport())
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "credentialed"}})

	resp, _ := e.raw("s", "GET http://Upstream.Test:8080/x HTTP/1.1\r\nHost: other.example\r\n\r\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain = %d", resp.StatusCode)
	}
	if got := plain.requests(); len(got) != 1 || got[0].host != "Upstream.Test:8080" {
		t.Fatalf("upstream saw %+v, want Host from the request-target (RFC 7230 §5.4)", got)
	}
	if resp, _ := do(t, e.client("s", true), newRequest(t, "GET", "https://MiXeD.Test/", nil)); resp.StatusCode != http.StatusOK {
		t.Fatalf("passthrough = %d", resp.StatusCode)
	}
	if d := e.dials(); !slices.Equal(d, []string{"Upstream.Test:8080", "MiXeD.Test:443"}) {
		t.Fatalf("dialed %v, want the evaluated host strings", d)
	}
}

func TestOnlyAnExactRuleMarksTheDial(t *testing.T) {
	for _, tc := range []struct {
		name, def, rule string
		named           bool
	}{
		{"exact rule", "deny", "127.0.0.1", true},
		{"exact rule beside default allow", "allow", "127.0.0.1", true},
		{"wildcard rule", "deny", "127.0.0.*", false},
		{"default allow", "allow", "other.example", false},
	} {
		for _, intercept := range []string{"all", "credentialed"} {
			t.Run(tc.name+" "+intercept, func(t *testing.T) {
				e := newEnv(t)
				secure, plain := e.upstream(true, nil), e.upstream(false, nil)
				e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{
					Default: tc.def, Intercept: intercept, Rules: []api.EgressRule{{Host: tc.rule}},
				}})
				for _, u := range []string{secure.URL, plain.URL} {
					if resp, _ := do(t, e.client("s", true), newRequest(t, "GET", u, nil)); resp.StatusCode != http.StatusOK {
						t.Fatalf("GET %s = %d", u, resp.StatusCode)
					}
				}
				if got := e.namedDials(); !slices.Equal(got, []bool{tc.named, tc.named}) {
					t.Fatalf("dials marked %v, want %v for both", got, tc.named)
				}
			})
		}
	}
}

func TestConnectionOfANamedDialIsNotReusedForAnother(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", api.EgressConfigRequest{Policy: api.EgressPolicy{
		Default: "allow", Rules: []api.EgressRule{{Host: "127.0.0.1", PathPrefix: ptr("/g/app.git")}},
	}})
	c := e.client("s", false)
	for _, path := range []string{"/g/app.git/x", "/g/app.git/y", "/other", "/g/app.git/z"} {
		if resp, _ := do(t, c, newRequest(t, "GET", up.URL+path, nil)); resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
	}
	if got := e.namedDials(); !slices.Equal(got, []bool{true, false, true}) {
		t.Fatalf("dials marked %v, want one per change of decision: true, false, true", got)
	}
}

func TestNewProxyRejectsBadCA(t *testing.T) {
	store, _ := OpenStore(filepath.Join(t.TempDir(), "egress.json"))
	ca, other := newCA(t, "a"), newCA(t, "b")
	leaf := ca.serverCert(t)
	leafKey, _ := x509.MarshalECPrivateKey(leaf.PrivateKey.(*ecdsa.PrivateKey))
	for name, pair := range map[string][2][]byte{
		"mismatched key": {ca.certPEM, other.keyPEM},
		"not a CA":       {pemBlock("CERTIFICATE", leaf.Certificate[0]), pemBlock("EC PRIVATE KEY", leafKey)},
	} {
		if _, err := NewProxy(store, pair[0], pair[1], nil, nil); err == nil {
			t.Fatalf("%s: NewProxy accepted it", name)
		}
	}
	if _, err := NewProxy(store, ca.certPEM, ca.keyPEM, nil, []byte("junk")); err == nil {
		t.Fatal("NewProxy accepted extra roots without certificates")
	}
}

func TestExecEnv(t *testing.T) {
	const bundle = "/etc/ssl/certs/ca-certificates.crt"
	const proxyURL = "http://127.0.0.1:3128"
	const loopback = "localhost,127.0.0.1,::1"
	want := map[string]string{
		"HTTP_PROXY": proxyURL, "HTTPS_PROXY": proxyURL, "http_proxy": proxyURL, "https_proxy": proxyURL,
		"ALL_PROXY": proxyURL, "NO_PROXY": loopback, "no_proxy": loopback,
		"NODE_EXTRA_CA_CERTS": bundle, "GIT_SSL_CAINFO": bundle, "REQUESTS_CA_BUNDLE": bundle,
		"CURL_CA_BUNDLE": bundle, "SSL_CERT_FILE": bundle, "PIP_CERT": bundle,
	}
	if got := ExecEnv(bundle); !maps.Equal(got, want) {
		t.Fatalf("ExecEnv = %v, want %v", got, want)
	}
}

func TestLeafCertificates(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.client("s", false)
	c.Transport.(*http.Transport).TLSClientConfig.ServerName = "LocalHost"
	resp, _ := do(t, c, newRequest(t, "GET", up.URL+"/", nil))
	if leaf := resp.TLS.PeerCertificates[0]; !slices.Equal(leaf.DNSNames, []string{"localhost"}) || len(leaf.IPAddresses) != 0 {
		t.Fatalf("leaf for SNI LocalHost has DNS %v IP %v", leaf.DNSNames, leaf.IPAddresses)
	}
	if got := up.requests(); len(got) != 1 || !slices.Equal(got[0].auth, []string{"Bearer A"}) {
		t.Fatalf("upstream saw %+v", got)
	}

	cache := e.proxy.certs
	first, err := cache.get("example.com")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := cache.get("EXAMPLE.com"); again != first {
		t.Fatal("leaf not cached by name")
	}
	for i := range maxCachedLeaves + 10 {
		if _, err := cache.get(fmt.Sprintf("h%d.example", i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(cache.leaves); n > maxCachedLeaves {
		t.Fatalf("cache holds %d leaves, bound is %d", n, maxCachedLeaves)
	}
}

func (e *testEnv) clientVia(serve func(context.Context, string, net.Conn), session string) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(e.proxyCA.cert)
	pool.AddCert(e.upCA.cert)
	tr := &http.Transport{
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "egress.invalid:3128"}),
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			a, b := net.Pipe()
			go serve(context.Background(), session, b)
			return a, nil
		},
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}
	e.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func TestForeignOriginGetsNoCredential(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	own := "127.0.0.1:" + strconv.Itoa(up.Listener.Addr().(*net.TCPAddr).Port)
	cases := map[string]map[string]string{
		"cross-site":    {"Sec-Fetch-Site": "cross-site"},
		"same-site":     {"Sec-Fetch-Site": "same-site"},
		"other-origin":  {"Origin": "https://evil.example"},
		"other-port":    {"Origin": "https://127.0.0.1:8443"},
		"opaque-origin": {"Origin": "null"},
		"other-scheme":  {"Sec-Fetch-Site": "same-origin", "Origin": "http://" + own},
	}
	for id, headers := range cases {
		t.Run(id, func(t *testing.T) {
			before := len(up.requests())
			req := newRequest(t, "GET", up.URL+"/x", nil)
			req.Header.Set("Authorization", "page-supplied")
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			if resp, _ := do(t, e.client("s", true), req); resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			got := up.requests()[before:]
			if len(got) != 1 || len(got[0].auth) != 0 {
				t.Fatalf("upstream saw %+v, want no Authorization", got)
			}
		})
	}
}

func TestEchoedMethodGetsNoCredential(t *testing.T) {
	e := newEnv(t)
	echo := func(w http.ResponseWriter, r *http.Request) { r.Header.Write(w) }
	tunneled, plain := e.upstream(true, echo), e.upstream(false, echo)
	e.set("s", injectConfig("127.0.0.1", "A"))
	for _, method := range []string{"TRACE", "trace", "TRACK", "Track"} {
		for _, up := range []*upstream{tunneled, plain} {
			t.Run(method+" "+up.URL, func(t *testing.T) {
				before := len(up.requests())
				req := newRequest(t, method, up.URL+"/x", nil)
				req.Header.Set("X-Kept", "1")
				resp, body := do(t, e.client("s", false), req)
				if resp.StatusCode != http.StatusOK || !strings.Contains(body, "X-Kept: 1") {
					t.Fatalf("got %d %q, want the echoed request", resp.StatusCode, body)
				}
				if strings.Contains(body, "Bearer A") {
					t.Fatalf("the reply echoed the secret: %q", body)
				}
				got := up.requests()[before:]
				if len(got) != 1 || got[0].method != method || len(got[0].auth) != 0 {
					t.Fatalf("upstream saw %+v, want one %s without Authorization", got, method)
				}
			})
		}
	}
}

func TestOwnOriginGetsCredential(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	own := "127.0.0.1:" + strconv.Itoa(up.Listener.Addr().(*net.TCPAddr).Port)
	cases := map[string]map[string]string{
		"not-a-browser":           {},
		"typed-navigation":        {"Sec-Fetch-Site": "none"},
		"same-origin":             {"Sec-Fetch-Site": "same-origin", "Origin": "https://" + own},
		"same-origin-on-its-port": {"Origin": " HTTPS://" + own + " "},
	}
	for id, headers := range cases {
		t.Run(id, func(t *testing.T) {
			before := len(up.requests())
			req := newRequest(t, "GET", up.URL+"/x", nil)
			req.Header.Set("Authorization", "page-supplied")
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			if resp, _ := do(t, e.client("s", true), req); resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			got := up.requests()[before:]
			if len(got) != 1 || !slices.Equal(got[0].auth, []string{"Bearer A"}) {
				t.Fatalf("upstream saw %+v, want Bearer A", got)
			}
		})
	}
}

func TestBrowserWithoutFetchMetadataGetsNoCredential(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(false, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	req := newRequest(t, "GET", up.URL+"/plain", nil)
	req.Header.Set("Authorization", "page-supplied")
	resp, _ := do(t, e.clientVia(e.proxy.ServeBrowserConn, "s"), req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := up.requests(); len(got) != 1 || len(got[0].auth) != 0 {
		t.Fatalf("upstream saw %+v, want no Authorization", got)
	}
}

func TestBrowserInterceptedExchangeInheritsMark(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	req := newRequest(t, "GET", up.URL+"/x", nil)
	do(t, e.clientVia(e.proxy.ServeBrowserConn, "s"), req)
	if got := up.requests(); len(got) != 1 || len(got[0].auth) != 0 {
		t.Fatalf("upstream saw %+v, want no Authorization", got)
	}
}

func TestBrowserOwnOriginGetsCredential(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, nil)
	e.set("s", injectConfig("127.0.0.1", "A"))
	for _, site := range []string{"same-origin", "none"} {
		t.Run(site, func(t *testing.T) {
			before := len(up.requests())
			req := newRequest(t, "GET", up.URL+"/x", nil)
			req.Header.Set("Sec-Fetch-Site", site)
			do(t, e.clientVia(e.proxy.ServeBrowserConn, "s"), req)
			got := up.requests()[before:]
			if len(got) != 1 || !slices.Equal(got[0].auth, []string{"Bearer A"}) {
				t.Fatalf("upstream saw %+v, want Bearer A", got)
			}
		})
	}
}

func TestOriginOf(t *testing.T) {
	for _, c := range []struct{ scheme, host, port, want string }{
		{"https", "Example.COM", "443", "https://example.com"},
		{"http", "example.com", "80", "http://example.com"},
		{"https", "example.com", "8443", "https://example.com:8443"},
		{"http", "example.com", "443", "http://example.com:443"},
		{"https", "::1", "443", "https://[::1]"},
		{"http", "2001:DB8::1", "8080", "http://[2001:db8::1]:8080"},
	} {
		if got := originOf(c.scheme, c.host, c.port); got != c.want {
			t.Errorf("originOf(%q,%q,%q) = %q, want %q", c.scheme, c.host, c.port, got, c.want)
		}
	}
}

func wsEcho(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer c.CloseNow()
	for {
		typ, msg, err := c.Read(r.Context())
		if err != nil || c.Write(r.Context(), typ, msg) != nil || r.URL.Query().Has("once") {
			return
		}
	}
}

func wsDial(t *testing.T, c *http.Client, target string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return websocket.Dial(ctx, target, &websocket.DialOptions{HTTPClient: c, HTTPHeader: header})
}

func wsEchoes(t *testing.T, c *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if typ, msg, err := c.Read(ctx); err != nil || typ != websocket.MessageText || string(msg) != "hello" {
		t.Fatalf("read %v %q %v, want the echo of hello", typ, msg, err)
	}
}

func wantHandshakeStatus(t *testing.T, resp *http.Response, err error, code int) {
	t.Helper()
	if err == nil || resp == nil || resp.StatusCode != code {
		got := 0
		if resp != nil {
			got = resp.StatusCode
		}
		t.Fatalf("handshake = %d (%v), want %d", got, err, code)
	}
}

func (e *testEnv) tunnelClient(session, target string) (*http.Client, *rawConn) {
	e.t.Helper()
	tunnel := e.open(session)
	if resp, _ := tunnel.roundTrip(e.t, "CONNECT "+target+" HTTP/1.1\r\n\r\n"); resp.StatusCode != http.StatusOK {
		e.t.Fatalf("CONNECT %s = %d", target, resp.StatusCode)
	}
	conn := &bufferedConn{Conn: tunnel.Conn, r: tunnel.br}
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil }}
	return &http.Client{Transport: tr}, tunnel
}

func TestWebSocketRelayed(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, wsEcho)
	e.set("s", injectConfig("127.0.0.1", "A"))
	c, resp, err := wsDial(t, e.client("s", true), "wss://"+up.hostport()+"/ws", http.Header{"Authorization": {"page-supplied"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if resp.TLS == nil || resp.TLS.PeerCertificates[0].Issuer.CommonName != "proxy-ca" {
		t.Fatal("the handshake was not intercepted")
	}
	wsEchoes(t, c)
	if err := c.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close handshake: %v", err)
	}
	if got := up.requests(); len(got) != 1 || !slices.Equal(got[0].auth, []string{"Bearer A"}) {
		t.Fatalf("upstream saw %+v, want exactly Authorization: Bearer A", got)
	}
}

func TestWebSocketDeniedHost(t *testing.T) {
	e := newEnv(t)
	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.client("s", true)
	if _, _, err := wsDial(t, c, "wss://evil.example/ws", nil); err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("wss dial error = %v, want the CONNECT's 403", err)
	}
	_, resp, err := wsDial(t, c, "ws://evil.example/ws", nil)
	wantHandshakeStatus(t, resp, err, http.StatusForbidden)
	if d := e.dials(); len(d) != 0 {
		t.Fatalf("denied handshakes dialed %v", d)
	}
}

func TestWebSocketDeniedPath(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, wsEcho)
	cfg := injectConfig("127.0.0.1", "A")
	cfg.Policy.Rules[0].PathPrefix = ptr("/git/app.git")
	e.set("s", cfg)
	_, resp, err := wsDial(t, e.client("s", true), "wss://"+up.hostport()+"/ws", nil)
	wantHandshakeStatus(t, resp, err, http.StatusForbidden)
	if got := up.requests(); len(got) != 0 {
		t.Fatalf("upstream saw %+v", got)
	}
}

func TestWebSocketForeignOrigin(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(true, wsEcho)
	e.set("s", injectConfig("127.0.0.1", "A"))
	header := http.Header{"Origin": {"https://evil.example"}, "Authorization": {"page-supplied"}}
	c, _, err := wsDial(t, e.client("s", true), "wss://"+up.hostport()+"/ws", header)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	wsEchoes(t, c)
	if got := up.requests(); len(got) != 1 || len(got[0].auth) != 0 {
		t.Fatalf("upstream saw %+v, want no Authorization", got)
	}
}

func TestWebSocketOverPlainHTTPInTunnel(t *testing.T) {
	for _, closer := range []string{"client", "upstream"} {
		t.Run(closer+"-closes", func(t *testing.T) {
			e := newEnv(t)
			ended := make(chan struct{})
			up := e.upstream(false, func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				wsEcho(w, r)
			})
			e.set("s", injectConfig("127.0.0.1", "A"))
			hc, tunnel := e.tunnelClient("s", up.hostport())
			target := "ws://" + up.hostport() + "/ws"
			if closer == "upstream" {
				target += "?once"
			}
			c, _, err := wsDial(t, hc, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			wsEchoes(t, c)
			if closer == "client" {
				c.CloseNow()
			}
			for name, ch := range map[string]<-chan struct{}{"the proxy connection": tunnel.served, "the upstream": ended} {
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s outlived the %s's close", name, closer)
				}
			}
			if got := up.requests(); len(got) != 1 || !slices.Equal(got[0].auth, []string{"Bearer A"}) {
				t.Fatalf("upstream saw %+v, want exactly Authorization: Bearer A", got)
			}
		})
	}
}

func TestUnwantedSwitchBadGateway(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(false, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" + r.URL.Query().Get("h") + "\r\n")
		brw.Flush()
	})
	e.set("s", injectConfig("127.0.0.1", "A"))
	const upgrade = "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n"
	for name, c := range map[string]struct{ request, reply string }{
		"not-requested":    {"", "Connection: Upgrade\r\nUpgrade: websocket\r\n"},
		"other-protocol":   {upgrade, "Connection: Upgrade\r\nUpgrade: h2c\r\n"},
		"no-upgrade-reply": {upgrade, ""},
	} {
		t.Run(name, func(t *testing.T) {
			target := up.URL + "/ws?h=" + url.QueryEscape(c.reply)
			resp, body := e.raw("s", "GET "+target+" HTTP/1.1\r\nHost: 127.0.0.1\r\n"+c.request+"\r\n")
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("got %d %q, want 502", resp.StatusCode, body)
			}
		})
	}
}

func TestUpgradeRequested(t *testing.T) {
	for _, c := range []struct {
		connection, upgrade []string
		want                bool
	}{
		{[]string{"Upgrade"}, []string{"websocket"}, true},
		{[]string{"keep-alive, UPGRADE"}, []string{"WebSocket"}, true},
		{[]string{"keep-alive", "upgrade"}, []string{"h2c, websocket"}, true},
		{[]string{"X-Hop"}, []string{"websocket"}, false},
		{[]string{"upgrades"}, []string{"websocket"}, false},
		{[]string{"Upgrade"}, []string{"h2c"}, false},
		{[]string{"Upgrade"}, nil, false},
		{nil, []string{"websocket"}, false},
	} {
		h := http.Header{}
		if c.connection != nil {
			h["Connection"] = c.connection
		}
		if c.upgrade != nil {
			h["Upgrade"] = c.upgrade
		}
		if got := upgradeRequested(h); got != c.want {
			t.Errorf("upgradeRequested(%v) = %v, want %v", h, got, c.want)
		}
	}
}

func TestWebSocketFrameSentWithHandshake(t *testing.T) {
	e := newEnv(t)
	up := e.upstream(false, wsEcho)
	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.open("s")
	frame := []byte{0x81, 0x85, 1, 2, 3, 4}
	for i, b := range []byte("hello") {
		frame = append(frame, b^byte(i%4+1))
	}
	handshake := "GET " + up.URL + "/ws HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	go c.Write(append([]byte(handshake), frame...))
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake = %v %v, want 101", resp, err)
	}
	if accept := resp.Header.Get("Sec-WebSocket-Accept"); accept != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("Sec-WebSocket-Accept = %q, want the upstream's", accept)
	}
	echo := make([]byte, 7)
	if _, err := io.ReadFull(c.br, echo); err != nil || string(echo) != "\x81\x05hello" {
		t.Fatalf("echo = %q %v, want the frame sent with the handshake echoed", echo, err)
	}
}

// stuckUpstream answers a websocket handshake and nothing else, and reads no further than the request's head.
func (e *testEnv) stuckUpstream() (hostport string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			e.t.Cleanup(func() { c.Close() })
			go func() {
				req, err := http.ReadRequest(bufio.NewReader(io.LimitReader(c, 4096)))
				if err == nil && req.URL.Path == "/ws" {
					io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestEveryRelayEndsWithItsSession(t *testing.T) {
	const upload = "POST /up HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000000000\r\n\r\n"
	connect := func(up string) string { return "CONNECT " + up + " HTTP/1.1\r\n\r\n" }
	for name, mode := range map[string]struct {
		host   string // the one the policy injects into
		open   func(up string) string
		status int
		then   string
	}{
		"websocket": {"127.0.0.1", func(up string) string {
			return "GET http://" + up + "/ws HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
		}, 101, ""},
		"upload": {"127.0.0.1", func(up string) string {
			return strings.Replace(upload, "/up", "http://"+up+"/up", 1)
		}, 0, ""},
		"tunnel":             {"other.test", connect, 200, ""},
		"intercepted tunnel": {"127.0.0.1", connect, 200, upload},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			up := e.stuckUpstream()
			cfg := injectConfig(mode.host, "A")
			cfg.Policy.Default = "allow"
			e.set("s", cfg)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a, b := net.Pipe()
			defer a.Close()
			served := make(chan struct{})
			go func() {
				e.proxy.ServeConn(ctx, "s", b)
				close(served)
			}()
			a.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(a, mode.open(up)); err != nil {
				t.Fatal(err)
			}
			if mode.status != 0 {
				resp, err := http.ReadResponse(bufio.NewReader(a), nil)
				if err != nil || resp.StatusCode != mode.status {
					t.Fatalf("opening = %v, %v; want %d", resp, err, mode.status)
				}
			}
			if _, err := io.WriteString(a, mode.then); err != nil {
				t.Fatal(err)
			}
			chunk := make([]byte, 64<<10)
			for sent := 0; ; sent += len(chunk) {
				if sent > 64<<20 {
					t.Fatal("the upstream never pushed back")
				}
				a.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
				if _, err := a.Write(chunk); err != nil {
					if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
						t.Fatal(err)
					}
					break
				}
			}
			cancel()
			select {
			case <-served:
			case <-time.After(5 * time.Second):
				t.Fatal("the relay outlived its session")
			}
		})
	}
}

func credentialed(rules ...api.EgressRule) api.EgressConfigRequest {
	return api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "deny", Intercept: "credentialed", Rules: rules}}
}

func tcpEcho(t *testing.T) (addr string, ended <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.Copy(c, c)
	}()
	return ln.Addr().String(), done
}

func (e *testEnv) echoTunnel(session string) (*rawConn, <-chan struct{}) {
	e.t.Helper()
	addr, ended := tcpEcho(e.t)
	tunnel := e.open(session)
	if resp, _ := tunnel.roundTrip(e.t, "CONNECT "+addr+" HTTP/1.1\r\n\r\n"); resp.StatusCode != http.StatusOK {
		e.t.Fatalf("CONNECT %s = %d", addr, resp.StatusCode)
	}
	tunnel.echoes(e.t)
	return tunnel, ended
}

func (c *rawConn) echoes(t *testing.T) {
	t.Helper()
	go c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c.br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("tunnel echoed %q, %v", buf, err)
	}
}

func wantEnded(t *testing.T, ends map[string]<-chan struct{}) {
	t.Helper()
	for name, ch := range ends {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s outlived the policy that allowed it", name)
		}
	}
}

func (e *testEnv) wantNoFlows() {
	e.t.Helper()
	e.proxy.mu.Lock()
	defer e.proxy.mu.Unlock()
	if n := len(e.proxy.flows); n != 0 {
		e.t.Fatalf("%d flows still tracked", n)
	}
}

func TestRecheckTunnel(t *testing.T) {
	allowed, elsewhere := api.EgressRule{Host: "127.0.0.1"}, api.EgressRule{Host: "192.0.2.1"}
	for name, c := range map[string]struct {
		next api.EgressConfigRequest
		kept bool
	}{
		"host-revoked":     {credentialed(elsewhere), false},
		"host-intercepted": {credentialed(api.EgressRule{Host: "127.0.0.1", Methods: []string{"GET"}}), false},
		"host-kept":        {credentialed(elsewhere, allowed), true},
		"host-not-named":   {api.EgressConfigRequest{Policy: api.EgressPolicy{Default: "allow", Intercept: "credentialed"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.set("s", credentialed(allowed))
			e.set("other", credentialed(allowed))
			tunnel, ended := e.echoTunnel("s")
			other, _ := e.echoTunnel("other")

			e.set("s", c.next)
			e.proxy.Recheck("s")
			if c.kept {
				tunnel.echoes(t)
			} else {
				wantEnded(t, map[string]<-chan struct{}{"the tunnel": tunnel.served, "its upstream": ended})
			}
			other.echoes(t)

			tunnel.Close()
			other.Close()
			wantEnded(t, map[string]<-chan struct{}{"the tunnel": tunnel.served, "the other tunnel": other.served})
			e.wantNoFlows()
		})
	}
}

func TestRecheckWebSocket(t *testing.T) {
	e := newEnv(t)
	ended := make(chan struct{})
	up := e.upstream(true, func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		wsEcho(w, r)
	})
	e.set("s", injectConfig("127.0.0.1", "A"))
	c, _, err := wsDial(t, e.client("s", true), "wss://"+up.hostport()+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	wsEchoes(t, c)

	e.set("s", injectConfig("127.0.0.1", "B"))
	e.proxy.Recheck("s")
	wsEchoes(t, c)

	e.set("s", injectConfig("192.0.2.1", "B"))
	e.proxy.Recheck("s")
	wantEnded(t, map[string]<-chan struct{}{"the upstream WebSocket": ended})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("read on the revoked WebSocket = %v, want it closed", err)
	}
}

func TestRecheckRequestInProgress(t *testing.T) {
	e := newEnv(t)
	started, ended := make(chan struct{}), make(chan struct{})
	up := e.upstream(false, func(_ http.ResponseWriter, r *http.Request) {
		defer close(ended)
		io.ReadFull(r.Body, make([]byte, 4))
		close(started)
		io.Copy(io.Discard, r.Body)
	})
	e.set("s", injectConfig("127.0.0.1", "A"))
	c := e.open("s")
	go c.Write([]byte("POST " + up.URL + "/upload HTTP/1.1\r\nHost: 127.0.0.1\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nping\r\n"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the upload never reached the upstream")
	}
	e.set("s", injectConfig("192.0.2.1", "A"))
	e.proxy.Recheck("s")
	wantEnded(t, map[string]<-chan struct{}{"the client connection": c.served, "the upload": ended})
	e.wantNoFlows()
}

func TestTrackAppliesPolicyStoredBeforeIt(t *testing.T) {
	e := newEnv(t)
	for host, want := range map[string]bool{"127.0.0.1": false, "192.0.2.1": true} {
		e.set("s", credentialed(api.EgressRule{Host: "127.0.0.1"}))
		ended := false
		x := &exchange{p: e.proxy, session: "s", end: func() { ended = true }}
		x.track(host, http.MethodConnect, nil, true)()
		if ended != want {
			t.Errorf("tracking a tunnel to %s ended it = %v, want %v", host, ended, want)
		}
	}
	e.wantNoFlows()
}
