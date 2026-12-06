package router

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/sessionid"
)

const (
	defaultStatusTTL  = 2 * time.Second
	statusTimeout     = time.Second
	defaultListen     = ":9000"
	noNode            = "No sandbox node is available"
	sessionNotFound   = "Session not found or already closed"
	apiKeyHeader      = "X-API-Key"
	sessionPathPrefix = "/session/"
)

type Config struct {
	Nodes     map[string]*url.URL
	ClientKey string
	NodeKey   string
	StatusTTL time.Duration
	Listen    string
}

func LoadConfig() (Config, error) {
	cfg := Config{
		Nodes:     map[string]*url.URL{},
		ClientKey: os.Getenv("POC_API_KEY"),
		NodeKey:   os.Getenv("POC_NODE_API_KEY"),
		StatusTTL: defaultStatusTTL,
		Listen:    os.Getenv("POC_LISTEN"),
	}
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if cfg.ClientKey == "" || cfg.NodeKey == "" {
		return Config{}, errors.New("POC_API_KEY and POC_NODE_API_KEY are required")
	}
	for _, entry := range strings.Split(os.Getenv("POC_ROUTER_NODES"), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, raw, ok := strings.Cut(entry, "=")
		u, err := url.Parse(raw)
		if !ok || name == "" || err != nil || u.Scheme == "" || u.Host == "" {
			return Config{}, fmt.Errorf("invalid POC_ROUTER_NODES entry %q", entry)
		}
		if _, dup := cfg.Nodes[name]; dup {
			return Config{}, fmt.Errorf("duplicate node %q", name)
		}
		cfg.Nodes[name] = u
	}
	if len(cfg.Nodes) == 0 {
		return Config{}, errors.New("POC_ROUTER_NODES is required")
	}
	return cfg, nil
}

type nodeState struct {
	name   string
	target *url.URL
	proxy  *httputil.ReverseProxy

	mu       sync.Mutex
	fetched  time.Time
	healthy  bool
	sessions int
}

type router struct {
	cfg    Config
	nodes  []*nodeState
	byName map[string]*nodeState
	client *http.Client
}

func NewHandler(cfg Config) http.Handler {
	if cfg.StatusTTL <= 0 {
		cfg.StatusTTL = defaultStatusTTL
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	rt := &router{cfg: cfg, byName: map[string]*nodeState{}, client: &http.Client{Transport: transport}}
	for name, target := range cfg.Nodes {
		n := &nodeState{name: name, target: target}
		n.proxy = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Header.Del(apiKeyHeader)
				pr.Out.Header.Set(apiKeyHeader, cfg.NodeKey)
			},
			Transport:     transport,
			FlushInterval: -1,
			ErrorHandler:  rt.proxyError,
		}
		rt.nodes = append(rt.nodes, n)
		rt.byName[name] = n
	}
	sort.Slice(rt.nodes, func(i, j int) bool { return rt.nodes[i].name < rt.nodes[j].name })
	return rt
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && (path == "/-/health/" || path == "/-/version/" || path == "/-/capabilities/"):
		rt.anyNode(w, r)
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

func (rt *router) authorized(w http.ResponseWriter, r *http.Request) bool {
	key := r.Header.Get(apiKeyHeader)
	switch {
	case key == "":
		writeDetail(w, http.StatusForbidden, "API Key header is missing")
	case subtle.ConstantTimeCompare([]byte(key), []byte(rt.cfg.ClientKey)) != 1:
		writeDetail(w, http.StatusForbidden, "Invalid API Key")
	default:
		return true
	}
	return false
}

func (rt *router) anyNode(w http.ResponseWriter, r *http.Request) {
	n := rt.pick(r.Context(), false)
	if n == nil {
		writeDetail(w, http.StatusServiceUnavailable, noNode)
		return
	}
	n.proxy.ServeHTTP(w, r)
}

func (rt *router) create(w http.ResponseWriter, r *http.Request) {
	n := rt.pick(r.Context(), true)
	if n == nil {
		writeDetail(w, http.StatusServiceUnavailable, noNode)
		return
	}
	n.proxy.ServeHTTP(w, r)
}

func (rt *router) session(w http.ResponseWriter, r *http.Request) {
	id, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, sessionPathPrefix), "/")
	var n *nodeState
	if name, _, err := sessionid.Parse(id); err == nil {
		n = rt.byName[name]
	}
	if n == nil {
		if r.Method == http.MethodDelete && strings.TrimPrefix(r.URL.Path, sessionPathPrefix) == id+"/" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeDetail(w, http.StatusNotFound, sessionNotFound)
		return
	}
	n.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, id)))
}

type sessionKey struct{}

func (rt *router) proxyError(w http.ResponseWriter, r *http.Request, _ error) {
	if id, ok := r.Context().Value(sessionKey{}).(string); ok {
		writeDetail(w, http.StatusServiceUnavailable, fmt.Sprintf("Session '%s' could not be reached", id))
		return
	}
	writeDetail(w, http.StatusServiceUnavailable, "Sandbox node could not be reached")
}

// pick returns the healthy node with the fewest sessions, ties by name. With reserve it counts
// the placement locally so a burst of creates inside one TTL spreads out.
func (rt *router) pick(ctx context.Context, reserve bool) *nodeState {
	type snapshot struct {
		n        *nodeState
		sessions int
		healthy  bool
	}
	snaps := make([]snapshot, len(rt.nodes))
	var wg sync.WaitGroup
	for i, n := range rt.nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessions, healthy := rt.status(ctx, n)
			snaps[i] = snapshot{n, sessions, healthy}
		}()
	}
	wg.Wait()

	var best *snapshot
	for i := range snaps {
		if snaps[i].healthy && (best == nil || snaps[i].sessions < best.sessions) {
			best = &snaps[i]
		}
	}
	if best == nil {
		return nil
	}
	if reserve {
		best.n.mu.Lock()
		best.n.sessions++
		best.n.mu.Unlock()
	}
	return best.n
}

func (rt *router) status(ctx context.Context, n *nodeState) (sessions int, healthy bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.fetched.IsZero() && time.Since(n.fetched) < rt.cfg.StatusTTL {
		return n.sessions, n.healthy
	}
	st, err := rt.fetchStatus(ctx, n)
	if ctx.Err() != nil {
		return n.sessions, false
	}
	n.fetched, n.healthy = time.Now(), err == nil
	if err == nil {
		n.sessions = st.Sessions
	}
	return n.sessions, n.healthy
}

func (rt *router) fetchStatus(ctx context.Context, n *nodeState) (api.NodeStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.target.JoinPath("/-/node/").String(), nil)
	if err != nil {
		return api.NodeStatus{}, err
	}
	req.Header.Set(apiKeyHeader, rt.cfg.NodeKey)
	resp, err := rt.client.Do(req)
	if err != nil {
		return api.NodeStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return api.NodeStatus{}, fmt.Errorf("node status: http %d", resp.StatusCode)
	}
	var st api.NodeStatus
	err = json.NewDecoder(resp.Body).Decode(&st)
	return st, err
}

func writeDetail(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(api.ErrorMessage{Detail: detail})
}
