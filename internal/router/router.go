package router

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/sessionid"
)

const (
	defaultAnnounceSeconds = 5
	defaultForgetSeconds   = 86400
	envLocal               = "local"
	envProduction          = "production"
	nodesPath              = "/-/nodes/"
	maxAnnounceBody        = 1 << 20
	maxCreateBody          = 64 << 20
	noNode                 = "No sandbox node is available"
	noDockerNode           = "docker requires a node with a Docker engine runtime, and no node has one"
	sessionNotFound        = "Session not found or already closed"
	apiKeyHeader           = "X-API-Key"
	sessionPathPrefix      = "/session/"

	wsCloseNotFound websocket.StatusCode = 4404
)

type Config struct {
	ClientKey, NodeKey, Listen string
	AnnounceInterval           time.Duration
	ForgetAfter                time.Duration

	LogLevel               slog.Level
	SentryDSN, Environment string
	SentryTracesSampleRate float64
	SentrySendDefaultPII   bool
}

var Retired = envcfg.Retired

func WarnUnused(used []string) { envcfg.WarnUnused(used) }

func LoadConfig() (Config, error) {
	c, _, err := LoadConfigUsed()
	return c, err
}

func LoadConfigUsed() (Config, []string, error) {
	var r envcfg.Reader
	cfg := Config{
		Listen:                 r.Listen(),
		ClientKey:              r.Secret("DAIV_SANDBOX_API_KEY"),
		NodeKey:                r.Secret("DAIV_SANDBOX_NODE_API_KEY"),
		AnnounceInterval:       r.PositiveSeconds("DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS", defaultAnnounceSeconds),
		ForgetAfter:            r.PositiveSeconds("DAIV_SANDBOX_NODE_FORGET_SECONDS", defaultForgetSeconds),
		LogLevel:               r.Level("DAIV_SANDBOX_LOG_LEVEL"),
		SentryDSN:              r.Secret("DAIV_SANDBOX_SENTRY_DSN"),
		Environment:            r.Str("DAIV_SANDBOX_ENVIRONMENT", envProduction),
		SentryTracesSampleRate: r.Rate("DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE"),
		SentrySendDefaultPII:   r.Boolean("DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII", false),
	}
	if cfg.Environment != envProduction && cfg.Environment != envLocal {
		r.Fail("DAIV_SANDBOX_ENVIRONMENT must be %q or %q, got %q", envLocal, envProduction, cfg.Environment)
	}
	if cfg.ForgetAfter <= liveIntervals*cfg.AnnounceInterval {
		r.Fail("DAIV_SANDBOX_NODE_FORGET_SECONDS must be more than %d times DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS", liveIntervals)
	}
	if cfg.ClientKey == "" || cfg.NodeKey == "" {
		r.Fail("DAIV_SANDBOX_API_KEY and DAIV_SANDBOX_NODE_API_KEY are required")
	}
	return cfg, r.Used(), r.Err()
}

type router struct {
	cfg   Config
	nodes *table
	clock clock
	docs  map[string]http.HandlerFunc
}

type clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func NewHandler(cfg Config) http.Handler { return newHandler(cfg, realClock{}) }

func newHandler(cfg Config, c clock) *router {
	if cfg.AnnounceInterval <= 0 {
		cfg.AnnounceInterval = defaultAnnounceSeconds * time.Second
	}
	if cfg.ForgetAfter <= 0 {
		cfg.ForgetAfter = defaultForgetSeconds * time.Second
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	rt := &router{cfg: cfg, clock: c, docs: api.DocRoutes(obs.Version)}
	newProxy := func(target *url.URL) *httputil.ReverseProxy {
		return &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Header.Del(apiKeyHeader)
				pr.Out.Header.Set(apiKeyHeader, cfg.NodeKey)
			},
			Transport:     transport,
			FlushInterval: -1,
			ErrorHandler:  rt.proxyError,
		}
	}
	rt.nodes = newTable(c.Now, cfg.AnnounceInterval, cfg.ForgetAfter, newProxy)
	return rt
}

var slashedRoutes = map[string]bool{
	"POST /session/": true, "GET /-/health/": true, "GET /-/version/": true,
	"GET /-/capabilities/": true, "GET /-/nodes/": true,
}

func (rt *router) redirectSlash(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	var other string
	if slashedRoutes[r.Method+" "+path+"/"] {
		other = path + "/"
	} else if _, ok := rt.docs[r.Method+" "+strings.TrimSuffix(path, "/")]; ok && strings.HasSuffix(path, "/") {
		other = strings.TrimSuffix(path, "/")
	} else {
		return false
	}
	api.RedirectTo(w, r, other)
	return true
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if fn, ok := rt.docs[r.Method+" "+path]; ok {
		fn(w, r)
		return
	}
	if rt.redirectSlash(w, r) {
		return
	}
	switch {
	case r.Method == http.MethodGet && path == "/-/health/":
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodGet && path == "/-/version/":
		rt.proxyToLive(w, r, false, false)
	case r.Method == http.MethodGet && path == "/-/capabilities/":
		rt.capabilities(w, r)
	case r.Method == http.MethodPost && path == api.AnnouncePath:
		rt.announce(w, r)
	case r.Method == http.MethodGet && path == nodesPath:
		if rt.authorized(w, r) {
			writeJSON(w, http.StatusOK, rt.nodes.list())
		}
	case strings.HasPrefix(path, sessionPathPrefix):
		if !rt.authorized(w, r) {
			return
		}
		if r.Method == http.MethodPost && path == sessionPathPrefix {
			rt.create(w, r)
			return
		}
		rt.session(w, r)
	default:
		writeDetail(w, http.StatusNotFound, "Not Found")
	}
}

func (rt *router) announce(w http.ResponseWriter, r *http.Request) {
	if !checkKey(w, r, rt.cfg.NodeKey) {
		return
	}
	var a api.NodeAnnouncement
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAnnounceBody)).Decode(&a); err != nil {
		writeDetail(w, http.StatusUnprocessableEntity, "Invalid announcement")
		return
	}
	u, err := url.Parse(a.URL)
	switch {
	case !validNodeName(a.Name):
		writeDetail(w, http.StatusUnprocessableEntity, "Invalid node name")
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		writeDetail(w, http.StatusUnprocessableEntity, "Invalid node url")
	case a.Sessions < 0:
		writeDetail(w, http.StatusUnprocessableEntity, "Invalid session count")
	default:
		if rt.nodes.announce(a, u) {
			slog.Info("node announced", "node", a.Name, "host", u.Host, "version", a.Version)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func validNodeName(name string) bool {
	_, _, err := sessionid.Parse(sessionid.Format(name, strings.Repeat("0", 64)))
	return err == nil
}

func (rt *router) authorized(w http.ResponseWriter, r *http.Request) bool {
	return checkKey(w, r, rt.cfg.ClientKey)
}

func checkKey(w http.ResponseWriter, r *http.Request, want string) bool {
	key := r.Header.Get(apiKeyHeader)
	switch {
	case key == "":
		writeDetail(w, http.StatusForbidden, "API Key header is missing")
	case subtle.ConstantTimeCompare([]byte(key), []byte(want)) != 1:
		writeDetail(w, http.StatusForbidden, "Invalid API Key")
	default:
		return true
	}
	return false
}

// capabilities asks a node that runs engines first: the router places sessions with docker there.
func (rt *router) capabilities(w http.ResponseWriter, r *http.Request) {
	if p := rt.nodes.pick(false, true); p != nil {
		p.ServeHTTP(w, r)
		return
	}
	rt.proxyToLive(w, r, false, false)
}

func (rt *router) create(w http.ResponseWriter, r *http.Request) {
	docker, err := wantsDocker(w, r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeDetail(w, http.StatusRequestEntityTooLarge, "Request body too large")
			return
		}
		writeDetail(w, http.StatusBadRequest, "The request body could not be read")
		return
	}
	rt.proxyToLive(w, r, true, docker)
}

// wantsDocker reads the body and puts it back; the node answers for one that is not valid.
func wantsDocker(w http.ResponseWriter, r *http.Request) (bool, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCreateBody))
	if err != nil {
		return false, err
	}
	r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	var req struct {
		Docker bool `json:"docker"`
	}
	return json.Unmarshal(body, &req) == nil && req.Docker, nil
}

func (rt *router) proxyToLive(w http.ResponseWriter, r *http.Request, reserve, docker bool) {
	p := rt.await(r.Context(), func() *httputil.ReverseProxy { return rt.nodes.pick(reserve, docker) })
	if p == nil && docker && !rt.nodes.warmingUp() && !rt.nodes.knowsDocker() && rt.nodes.pick(false, false) != nil {
		writeDetail(w, http.StatusBadRequest, noDockerNode)
		return
	}
	if p == nil {
		writeDetail(w, http.StatusServiceUnavailable, noNode)
		return
	}
	p.ServeHTTP(w, r)
}

func (rt *router) session(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, sessionPathPrefix)
	id, _, _ := strings.Cut(rest, "/")
	var p *httputil.ReverseProxy
	name, _, err := sessionid.Parse(id)
	if err == nil {
		p = rt.await(r.Context(), func() *httputil.ReverseProxy { return rt.nodes.proxyFor(name) })
	}
	switch {
	case p != nil:
	case err == nil && rt.nodes.warmingUp():
		writeDetail(w, http.StatusServiceUnavailable, fmt.Sprintf("Session '%s' could not be reached", id))
		return
	default:
		unknownSession(w, r, strings.TrimPrefix(rest, id))
		return
	}
	p.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, id)))
}

// await retries find after each announcement while the router warms up, for at most one interval and a second.
func (rt *router) await(ctx context.Context, find func() *httputil.ReverseProxy) *httputil.ReverseProxy {
	var bound <-chan time.Time
	for {
		next := rt.nodes.nextAnnounce()
		if p := find(); p != nil || !rt.nodes.warmingUp() {
			return p
		}
		if bound == nil {
			bound = rt.clock.After(rt.cfg.AnnounceInterval + time.Second)
		}
		select {
		case <-next:
		case <-bound:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// unknownSession answers for an id that names no node as a node answers for a session it does not have.
func unknownSession(w http.ResponseWriter, r *http.Request, sub string) {
	switch {
	case r.Method == http.MethodDelete && sub == "/":
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && sub == "/browser/":
		writeJSON(w, http.StatusOK, api.BrowserStopResponse{})
	case r.Method == http.MethodGet && sub == "/browser/cdp" && hasToken(r.Header, "Connection", "upgrade") &&
		hasToken(r.Header, "Upgrade", "websocket"):
		opts := &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled}
		if c, err := websocket.Accept(w, r, opts); err == nil {
			_ = c.Close(wsCloseNotFound, "")
		}
	default:
		writeDetail(w, http.StatusNotFound, sessionNotFound)
	}
}

func hasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

type sessionKey struct{}

func (rt *router) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	slog.Warn("proxy to node failed", "method", r.Method, "path", r.URL.Path, "error", err)
	if id, ok := r.Context().Value(sessionKey{}).(string); ok {
		writeDetail(w, http.StatusServiceUnavailable, fmt.Sprintf("Session '%s' could not be reached", id))
		return
	}
	writeDetail(w, http.StatusServiceUnavailable, "Sandbox node could not be reached")
}

func writeDetail(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, api.ErrorMessage{Detail: detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
