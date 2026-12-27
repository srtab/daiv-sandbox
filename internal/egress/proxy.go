package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/policy"
)

const (
	maxHeaderBytes     = 1 << 20
	maxHostLen         = 253
	maxDrainBytes      = 256 << 10
	drainTimeout       = 2 * time.Second
	handshakeTimeout   = 30 * time.Second
	tlsHandshakeRecord = 0x16
	reasonInvalidHost  = "invalid-host"
)

var (
	errHeaderTooLarge = errors.New("egress: request header too large")
	statusBodies      = map[int]string{
		http.StatusBadRequest: "egress: bad request\n",
		http.StatusForbidden:  "egress: destination not allowed\n",
		http.StatusBadGateway: "egress: upstream request failed\n",
	}
	hopByHop  = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}
	authority = regexp.MustCompile(`^(?:\[([0-9A-Fa-f:.]+)\]|([A-Za-z0-9._-]+))(?::[0-9]{1,5})?$`)
	// RFC 9110's port is *DIGIT, so "host:" is valid; a request that gets a secret keeps the stricter form above.
	authorityAnyPort = regexp.MustCompile(`^(?:\[([0-9A-Fa-f:.]+)\]|([A-Za-z0-9._-]+))(?::[0-9]*)?$`)
)

type DialFunc func(ctx context.Context, hostport string, named bool) (net.Conn, error)

type Proxy struct {
	store *Store
	dial  DialFunc
	certs *leafCache
	roots *x509.CertPool
	logs  *logLimit

	mu    sync.Mutex
	flows map[*flow]struct{}
}

// flow is a tunnel or request in progress, kept so a policy update can evaluate it again.
type flow struct {
	session, host, method string
	path                  *string
	named                 bool
	end                   context.CancelFunc
}

func NewProxy(store *Store, caCertPEM, caKeyPEM []byte, dial DialFunc, extraRootsPEM []byte) (*Proxy, error) {
	certs, err := newLeafCache(caCertPEM, caKeyPEM)
	if err != nil {
		return nil, err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("egress: system roots: %w", err)
	}
	if len(extraRootsPEM) > 0 && !roots.AppendCertsFromPEM(extraRootsPEM) {
		return nil, errors.New("egress: extra roots PEM holds no certificate")
	}
	return &Proxy{store: store, dial: dial, certs: certs, roots: roots, logs: newLogLimit(), flows: map[*flow]struct{}{}}, nil
}

// ServeConn serves one connection the sandbox opened to its proxy port, then closes c.
func (p *Proxy) ServeConn(ctx context.Context, sessionID string, c net.Conn) {
	p.serve(ctx, sessionID, c, false)
}

// ServeBrowserConn is ServeConn for a browser's connection: requests without fetch metadata count as
// another origin's.
func (p *Proxy) ServeBrowserConn(ctx context.Context, sessionID string, c net.Conn) {
	p.serve(ctx, sessionID, c, true)
}

func (p *Proxy) serve(ctx context.Context, sessionID string, c net.Conn, browser bool) {
	defer c.Close()
	ctx, end := context.WithCancel(ctx)
	defer end()
	stop := context.AfterFunc(ctx, func() {
		// A yamux Close leaves a blocked Read waiting; the deadline wakes it.
		c.SetReadDeadline(time.Now())
		c.Close()
	})
	defer stop()
	x := p.newExchange(sessionID, c, c)
	x.browser, x.end = browser, end
	defer x.closeUpstream()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic serving an egress connection, closing it", obs.SessionKey, sessionID, "panic", fmt.Sprint(r))
		}
	}()
	x.serveProxy(ctx)
}

func (p *Proxy) evaluate(sessionID, host, method string, path *string) (d policy.Decision) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("egress policy evaluation panicked, failing closed", obs.SessionKey, sessionID,
				"method", clip(method, maxLoggedValue), "host", host, "panic", fmt.Sprint(r))
			d = policy.Decision{}
		}
	}()
	ev, ok := p.store.Get(sessionID)
	if !ok {
		p.logs.log(slog.LevelWarn, sessionID, "session has no egress policy, failing closed")
		return policy.Decision{}
	}
	return ev.Evaluate(host, method, path)
}

// Recheck closes the session's open connections that its current policy no longer allows.
func (p *Proxy) Recheck(sessionID string) {
	p.mu.Lock()
	var open []*flow
	for f := range p.flows {
		if f.session == sessionID {
			open = append(open, f)
		}
	}
	p.mu.Unlock()
	for _, f := range open {
		p.recheck(f)
	}
}

func (p *Proxy) recheck(f *flow) {
	d := p.evaluate(f.session, f.host, f.method, f.path)
	tunnelNowIntercepted := f.method == http.MethodConnect && d.Intercept
	// The dialer checked the address with f.named, and would refuse a private one without it.
	privateNowRefused := f.named && !d.Named
	if d.Allow && !tunnelNowIntercepted && !privateNowRefused {
		return
	}
	p.logs.log(slog.LevelInfo, f.session, "closing an egress connection the policy no longer allows",
		"request", requestLabel(f.method, f.host))
	f.end()
}

func (p *Proxy) transport(target string, named bool, dial DialFunc) *http.Transport {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != target {
				return nil, fmt.Errorf("egress: transport for %s asked to dial %s", target, addr)
			}
			return dial(ctx, target, named)
		},
		TLSClientConfig:     &tls.Config{RootCAs: p.roots},
		TLSHandshakeTimeout: handshakeTimeout,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 1,
		Protocols:           &protocols,
	}
}

// headerLimit caps how much a request's header may read; http.ReadRequest itself is unbounded.
type headerLimit struct {
	r      io.Reader
	remain int64
}

func (l *headerLimit) Read(p []byte) (int, error) {
	if l.remain <= 0 {
		return 0, errHeaderTooLarge
	}
	if int64(len(p)) > l.remain {
		p = p[:l.remain]
	}
	n, err := l.r.Read(p)
	l.remain -= int64(n)
	return n, err
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// requestBody never drains on Close: the transport may close it from its own goroutine
// while the next request is being read from the same connection.
type requestBody struct {
	r   io.Reader
	eof atomic.Bool
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.eof.Store(true)
	}
	return n, err
}

func (b *requestBody) Close() error { return nil }

type exchange struct {
	p       *Proxy
	session string
	conn    net.Conn
	limit   *headerLimit
	br      *bufio.Reader
	bw      *bufio.Writer
	upKey   string
	up      *http.Transport
	browser bool
	end     context.CancelFunc
}

func (p *Proxy) newExchange(session string, conn net.Conn, r io.Reader) *exchange {
	limit := &headerLimit{r: r, remain: math.MaxInt64}
	return &exchange{
		p: p, session: session, conn: conn, limit: limit,
		br: bufio.NewReader(limit), bw: bufio.NewWriterSize(conn, 16<<10),
	}
}

// track exposes an allowed tunnel or request to Recheck until release is called.
func (x *exchange) track(host, method string, path *string, named bool) (release func()) {
	p, f := x.p, &flow{session: x.session, host: host, method: method, path: path, named: named, end: x.end}
	p.mu.Lock()
	p.flows[f] = struct{}{}
	p.mu.Unlock()
	// A policy stored after the caller's evaluation but before the insert was not applied to f.
	p.recheck(f)
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.flows, f)
	}
}

func (x *exchange) readRequest() (*http.Request, error) {
	x.limit.remain = maxHeaderBytes
	req, err := http.ReadRequest(x.br)
	x.limit.remain = math.MaxInt64
	if err != nil && !errors.Is(err, io.EOF) {
		x.writeStatus(http.StatusBadRequest)
	}
	return req, err
}

func (x *exchange) serveProxy(ctx context.Context) {
	req, err := x.readRequest()
	if err != nil {
		return
	}
	if req.Method == http.MethodConnect { //nolint:gocritic // forward answers 400 to any other spelling
		x.connect(ctx, req)
		return
	}
	for {
		port, ok := parsePort(req.URL.Port(), "80")
		if req.URL.Scheme != "http" || req.URL.Host == "" || !ok {
			x.writeStatus(http.StatusBadRequest)
			return
		}
		if !x.forward(ctx, req, "http", req.URL.Hostname(), port) {
			return
		}
		if req, err = x.readRequest(); err != nil {
			return
		}
	}
}

func (x *exchange) connect(ctx context.Context, req *http.Request) {
	host, port, err := net.SplitHostPort(req.RequestURI)
	port, ok := parsePort(port, "")
	if err != nil || !ok {
		x.writeStatus(http.StatusBadRequest)
		return
	}
	label := requestLabel(http.MethodConnect, host)
	if !validHost(host) {
		x.deny(req, label, &policy.BlockReason{Code: reasonInvalidHost})
		return
	}
	d := x.p.evaluate(x.session, host, http.MethodConnect, nil)
	if !d.Allow {
		x.deny(req, label, d.Block)
		return
	}
	if d.Intercept {
		x.intercept(ctx, host, port)
		return
	}
	defer x.track(host, http.MethodConnect, nil, d.Named)()
	x.passthrough(ctx, net.JoinHostPort(host, port), d.Named)
}

func (x *exchange) established() bool {
	x.bw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
	return x.bw.Flush() == nil
}

func (x *exchange) dial(ctx context.Context, target string, named bool) (net.Conn, error) {
	x.p.logs.log(slog.LevelDebug, x.session, "egress dial", "target", target)
	return x.p.dial(ctx, target, named)
}

func (x *exchange) passthrough(ctx context.Context, target string, named bool) {
	up, err := x.dial(ctx, target, named)
	if err != nil {
		x.p.logs.log(slog.LevelWarn, x.session, "egress dial failed", "target", target, "error", clipError(err))
		x.writeStatus(http.StatusBadGateway)
		return
	}
	defer up.Close()
	stop := context.AfterFunc(ctx, func() { up.Close() })
	defer stop()
	if !x.established() {
		return
	}
	done := make(chan struct{})
	obs.Go("egress half copy", func() {
		defer close(done)
		halfCopy(up, x.br, x.conn)
	})
	halfCopy(x.conn, up, up)
	<-done
}

func halfCopy(dst net.Conn, src io.Reader, srcConn net.Conn) {
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		srcConn.Close()
		return
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok && cw.CloseWrite() == nil {
		return
	}
	dst.Close()
}

func (x *exchange) intercept(ctx context.Context, host, port string) {
	if !x.established() {
		return
	}
	x.conn.SetDeadline(time.Now().Add(handshakeTimeout))
	first, err := x.br.Peek(1)
	if err != nil {
		return
	}
	var inner net.Conn = &bufferedConn{Conn: x.conn, r: x.br}
	scheme := "http"
	if first[0] == tlsHandshakeRecord {
		tc := tls.Server(inner, x.p.certs.serverTLS(host))
		if err := tc.Handshake(); err != nil {
			x.p.logs.log(slog.LevelWarn, x.session, "egress TLS handshake failed", "host", host, "error", clipError(err))
			return
		}
		inner, scheme = tc, "https"
	}
	x.conn.SetDeadline(time.Time{})
	t := x.p.newExchange(x.session, inner, inner)
	t.browser, t.end = x.browser, x.end
	defer t.closeUpstream()
	for {
		req, err := t.readRequest()
		if err != nil {
			return
		}
		if strings.EqualFold(req.Method, http.MethodConnect) || req.URL.Opaque != "" {
			t.writeStatus(http.StatusBadRequest)
			return
		}
		if !t.forward(ctx, req, scheme, host, port) {
			return
		}
	}
}

// forward evaluates req against host (the CONNECT target or absolute-URL host, never the Host
// header) and relays it; it reports whether the client connection may carry another request.
func (x *exchange) forward(ctx context.Context, req *http.Request, scheme, host, port string) bool {
	// Evaluate upper-cases the method and checks only reachability for CONNECT, so no spelling of
	// CONNECT may arrive here as an ordinary request.
	if strings.EqualFold(req.Method, http.MethodConnect) {
		x.writeStatus(http.StatusBadRequest)
		return false
	}
	label := requestLabel(req.Method, host)
	if !validHost(host) {
		x.deny(req, label, &policy.BlockReason{Code: reasonInvalidHost})
		return false
	}
	target := net.JoinHostPort(host, port)
	u := &url.URL{
		Scheme: scheme, Host: target, Path: req.URL.Path, RawPath: req.URL.RawPath,
		RawQuery: req.URL.RawQuery, ForceQuery: req.URL.ForceQuery,
	}
	path := u.RequestURI()
	d := x.p.evaluate(x.session, host, req.Method, &path)
	if !d.Allow {
		x.deny(req, label, d.Block)
		return false
	}
	form := authorityAnyPort
	if d.Inject != nil {
		form = authority
	}
	if !hostHeaderMatches(form, req.Host, host) {
		label = fmt.Sprintf("%s (Host header %q)", label, clip(req.Host, maxLoggedValue))
		x.deny(req, label, &policy.BlockReason{Code: policy.ReasonHostHeaderMismatch})
		return false
	}
	defer x.track(host, req.Method, &path, d.Named)()
	// A body would leave the transport reading x.br while relayUpgrade reads it too.
	upgrade := req.Body == http.NoBody && upgradeRequested(req.Header)
	removeHopByHop(req.Header)
	if d.Inject != nil {
		deleteHeader(req.Header, d.Inject.Name)
		if echoesHeaders(req.Method) {
			x.p.logs.log(slog.LevelWarn, x.session, "did not inject the header: the reply to this method may echo it",
				"header", d.Inject.Name, "method", clip(req.Method, maxLoggedValue), "host", host)
		} else if fromAnotherOrigin(req.Header, scheme, host, port, x.browser) {
			x.p.logs.log(slog.LevelWarn, x.session, "did not inject the header: another origin's page may have sent it",
				"header", d.Inject.Name, "host", host)
		} else {
			req.Header.Set(d.Inject.Name, d.Inject.Value)
		}
	}
	if upgrade {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header["User-Agent"] = []string{""}
	}
	body := &requestBody{r: req.Body}
	out := &http.Request{
		Method: req.Method, URL: u, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: req.Header, Host: req.Host, Body: http.NoBody, ContentLength: req.ContentLength,
		TransferEncoding: req.TransferEncoding, Trailer: req.Trailer,
	}
	if req.Body == http.NoBody {
		body.eof.Store(true)
	} else {
		out.Body = body
	}
	if strings.EqualFold(req.Header.Get("Expect"), "100-continue") {
		delete(req.Header, "Expect")
		if out.Body != http.NoBody && req.ProtoAtLeast(1, 1) {
			x.bw.WriteString("HTTP/1.1 100 Continue\r\n\r\n")
			if x.bw.Flush() != nil {
				return false
			}
		}
	}
	resp, err := x.upstream(scheme, target, d.Named).RoundTrip(out.WithContext(ctx))
	if err != nil {
		x.p.logs.log(slog.LevelWarn, x.session, "egress upstream failed", "request", label, "error", clipError(err))
		x.writeStatus(http.StatusBadGateway)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if upgrade {
			return x.relayUpgrade(ctx, resp)
		}
		x.writeStatus(http.StatusBadGateway)
		return false
	}
	return x.writeResponse(req, resp, req.Close || !body.eof.Load())
}

func (x *exchange) relayUpgrade(ctx context.Context, resp *http.Response) bool {
	up, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || !upgradeRequested(resp.Header) {
		x.writeStatus(http.StatusBadGateway)
		return false
	}
	stop := context.AfterFunc(ctx, func() { up.Close() })
	defer stop()
	removeHopByHop(resp.Header)
	resp.Header.Set("Connection", "Upgrade")
	resp.Header.Set("Upgrade", "websocket")
	x.bw.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.Header.Write(x.bw)
	x.bw.WriteString("\r\n")
	if x.bw.Flush() != nil {
		return false
	}
	done := make(chan struct{})
	obs.Go("egress websocket upload", func() {
		defer close(done)
		io.Copy(up, x.br)
		up.Close()
	})
	io.Copy(x.conn, up)
	x.conn.Close()
	up.Close()
	<-done
	return false
}

func (x *exchange) upstream(scheme, target string, named bool) *http.Transport {
	if key := fmt.Sprintf("%s://%s named=%t", scheme, target, named); x.up == nil || x.upKey != key {
		x.closeUpstream()
		x.up, x.upKey = x.p.transport(target, named, x.dial), key
	}
	return x.up
}

func (x *exchange) closeUpstream() {
	if x.up != nil {
		x.up.CloseIdleConnections()
	}
}

func (x *exchange) writeResponse(req *http.Request, resp *http.Response, closeConn bool) bool {
	removeHopByHop(resp.Header)
	bodyless := req.Method == http.MethodHead || resp.StatusCode < 200 ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified
	chunked := false
	if !bodyless {
		delete(resp.Header, "Content-Length")
		switch {
		case resp.ContentLength >= 0:
			resp.Header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		case req.ProtoAtLeast(1, 1):
			chunked = true
			resp.Header.Set("Transfer-Encoding", "chunked")
			if len(resp.Trailer) > 0 {
				resp.Header.Set("Trailer", strings.Join(slices.Sorted(maps.Keys(resp.Trailer)), ", "))
			}
		default:
			closeConn = true
		}
	}
	if closeConn {
		resp.Header.Set("Connection", "close")
	}
	_, reason, _ := strings.Cut(resp.Status, " ")
	if reason == "" {
		reason = http.StatusText(resp.StatusCode)
	}
	fmt.Fprintf(x.bw, "HTTP/1.1 %03d %s\r\n", resp.StatusCode, reason)
	resp.Header.Write(x.bw)
	x.bw.WriteString("\r\n")
	var err error
	switch {
	case bodyless:
	case resp.ContentLength >= 0:
		_, err = io.CopyN(x.bw, resp.Body, resp.ContentLength)
	case chunked:
		cw := httputil.NewChunkedWriter(x.bw)
		if err = copyFlushing(cw, resp.Body, x.bw); err == nil {
			cw.Close()
			resp.Trailer.Write(x.bw)
			x.bw.WriteString("\r\n")
		}
	default:
		err = copyFlushing(x.bw, resp.Body, x.bw)
	}
	if err == nil {
		err = x.bw.Flush()
	}
	return err == nil && !closeConn
}

// copyFlushing flushes the headers and then every chunk as it arrives, so a streamed response
// (SSE, git progress) is never held back waiting for the buffer to fill.
func copyFlushing(dst io.Writer, src io.Reader, bw *bufio.Writer) error {
	if err := bw.Flush(); err != nil {
		return err
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			if ferr := bw.Flush(); ferr != nil {
				return ferr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// deny commits the 403 before formatting the reason, as addon.py's _deny does.
func (x *exchange) deny(req *http.Request, label string, block *policy.BlockReason) {
	x.writeStatus(http.StatusForbidden)
	x.p.logs.log(slog.LevelInfo, x.session, "egress blocked", "request", label, "reason", describe(block))
	if req.Body == http.NoBody || strings.EqualFold(req.Header.Get("Expect"), "100-continue") {
		return
	}
	x.conn.SetReadDeadline(time.Now().Add(drainTimeout))
	io.CopyN(io.Discard, req.Body, maxDrainBytes)
}

func (x *exchange) writeStatus(code int) {
	body := statusBodies[code]
	fmt.Fprintf(x.bw, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		code, http.StatusText(code), len(body), body)
	x.bw.Flush()
}

func describe(b *policy.BlockReason) string {
	if b == nil {
		return "reason=blocked"
	}
	switch b.Code {
	case policy.ReasonMethodNotAllowed:
		return fmt.Sprintf("reason=method-not-allowed (matched rule host=%q, allows methods=[%s])",
			deref(b.Host), strings.Join(b.Methods, ", "))
	case policy.ReasonHostNotListed:
		return "reason=host-not-listed (no rule matched; default=deny)"
	case policy.ReasonPathNotListed:
		return fmt.Sprintf("reason=path-not-listed (no path_prefix rule covers path=%q; default=deny)", clip(deref(b.Path), maxLoggedValue))
	}
	return "reason=" + b.Code
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// validHost admits only what Evaluate lower-cases exactly as policy.py does: Go and Python
// fold non-ASCII differently, so anything else is denied before evaluation.
func validHost(h string) bool {
	if h == "" || len(h) > maxHostLen {
		return false
	}
	if strings.Contains(h, ":") {
		a, err := netip.ParseAddr(h)
		return err == nil && a.Zone() == ""
	}
	for i := range len(h) {
		c := h[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_') {
			return false
		}
	}
	return true
}

func parsePort(s, def string) (string, bool) {
	if s == "" {
		s = def
	}
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

// hostHeaderMatches ports addon.py's _host_header_matches: an absent Host header matches, and
// the port is ignored. hostHeader is req.Host, which for absolute-form is the URL authority.
func hostHeaderMatches(form *regexp.Regexp, hostHeader, host string) bool {
	if hostHeader == "" {
		return true
	}
	m := form.FindStringSubmatch(hostHeader)
	return m != nil && strings.EqualFold(m[1]+m[2], host)
}

func echoesHeaders(method string) bool {
	return strings.EqualFold(method, http.MethodTrace) || strings.EqualFold(method, "TRACK")
}

func deleteHeader(h http.Header, name string) {
	for k := range h {
		if strings.EqualFold(k, name) {
			delete(h, k)
		}
	}
}

func upgradeRequested(h http.Header) bool {
	return hasToken(h["Connection"], "upgrade") && hasToken(h["Upgrade"], "websocket")
}

func hasToken(values []string, token string) bool {
	for _, v := range values {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(textproto.TrimString(t), token) {
				return true
			}
		}
	}
	return false
}

func removeHopByHop(h http.Header) {
	for _, v := range h["Connection"] {
		for name := range strings.SplitSeq(v, ",") {
			if name = textproto.TrimString(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopByHop {
		delete(h, name)
	}
}
