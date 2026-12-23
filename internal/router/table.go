package router

import (
	"net/http/httputil"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
)

const (
	stateLive     = "live"
	stateStale    = "stale"
	stateDraining = "draining"

	liveIntervals = 3
)

type nodeState struct {
	url          *url.URL
	proxy        *httputil.ReverseProxy
	sessions     int
	reserved     int
	version      string
	draining     bool
	docker       bool
	lastSeen     time.Time
	clockWarning string
}

type nodeInfo struct {
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Sessions int       `json:"sessions"`
	Version  string    `json:"version"`
	Draining bool      `json:"draining"`
	Docker   bool      `json:"docker"`
	State    string    `json:"state"`
	LastSeen time.Time `json:"last_seen"`

	ClockWarning string `json:"clock_warning,omitempty"`
}

type table struct {
	mu        sync.Mutex
	nodes     map[string]*nodeState
	now       func() time.Time
	firstSeen time.Time
	announced chan struct{}
	interval  time.Duration
	forget    time.Duration
	newProxy  func(*url.URL) *httputil.ReverseProxy
}

func newTable(now func() time.Time, interval, forget time.Duration, newProxy func(*url.URL) *httputil.ReverseProxy) *table {
	return &table{
		nodes: map[string]*nodeState{}, now: now, announced: make(chan struct{}), interval: interval, forget: forget,
		newProxy: newProxy,
	}
}

// announce records a node's state; it reports whether the node is new or moved to another URL.
func (t *table) announce(a api.NodeAnnouncement, u *url.URL) (changed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.nodes[a.Name]
	if n == nil {
		n = &nodeState{}
		t.nodes[a.Name] = n
	}
	if n.proxy == nil || n.url.String() != u.String() {
		n.url, n.proxy, changed = u, t.newProxy(u), true
	}
	n.sessions, n.reserved = a.Sessions, 0
	n.version, n.draining, n.clockWarning = a.Version, a.Draining, a.ClockWarning
	n.docker, n.lastSeen = a.Docker, t.now()
	if t.firstSeen.IsZero() {
		t.firstSeen = n.lastSeen
	}
	close(t.announced)
	t.announced = make(chan struct{})
	return changed
}

// nextAnnounce returns a channel that the next accepted announcement closes.
func (t *table) nextAnnounce() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.announced
}

// proxyFor returns the proxy of a remembered node, dropping the node first if it has been forgotten.
func (t *table) proxyFor(name string) *httputil.ReverseProxy {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dropForgotten()
	if n := t.nodes[name]; n != nil {
		return n.proxy
	}
	return nil
}

// warmingUp is true until liveIntervals announcement intervals have passed since the first announcement.
func (t *table) warmingUp() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.firstSeen.IsZero() || t.now().Sub(t.firstSeen) < liveIntervals*t.interval
}

// pick returns the live node with the fewest sessions plus reservations, ties by name. With reserve the
// placement is counted locally until the node's next announcement; with docker only nodes that run engines count.
func (t *table) pick(reserve, docker bool) *httputil.ReverseProxy {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dropForgotten()
	var best *nodeState
	bestName := ""
	for name, n := range t.nodes {
		if t.state(n) != stateLive || docker && !n.docker {
			continue
		}
		if best == nil || n.sessions+n.reserved < best.sessions+best.reserved ||
			n.sessions+n.reserved == best.sessions+best.reserved && name < bestName {
			best, bestName = n, name
		}
	}
	if best == nil {
		return nil
	}
	if reserve {
		best.reserved++
	}
	return best.proxy
}

// knowsDocker reports whether a remembered node runs engines, even one that takes no sessions now.
func (t *table) knowsDocker() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dropForgotten()
	for _, n := range t.nodes {
		if n.docker {
			return true
		}
	}
	return false
}

func (t *table) list() []nodeInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dropForgotten()
	out := make([]nodeInfo, 0, len(t.nodes))
	for name, n := range t.nodes {
		out = append(out, nodeInfo{
			Name: name, URL: n.url.String(), Sessions: n.sessions, Version: n.version, Draining: n.draining, Docker: n.docker,
			State: t.state(n), LastSeen: n.lastSeen, ClockWarning: n.clockWarning,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (t *table) state(n *nodeState) string {
	switch {
	case t.now().Sub(n.lastSeen) > liveIntervals*t.interval:
		return stateStale
	case n.draining:
		return stateDraining
	}
	return stateLive
}

func (t *table) dropForgotten() {
	now := t.now()
	for name, n := range t.nodes {
		if now.Sub(n.lastSeen) >= t.forget {
			delete(t.nodes, name)
		}
	}
}
