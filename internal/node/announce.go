package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	announceTimeout = 2 * time.Second
	countTimeout    = 2 * time.Second

	FinalDrainTimeout = countTimeout + announceTimeout
)

type Announcer struct {
	m      *Manager
	cfg    Config
	lookup func(ctx context.Context, host string) ([]string, error)
	client *http.Client

	localAddr func(router string) (string, error)
	clientTo  func(target string) *http.Client

	mu            sync.Mutex
	failing       map[string]bool
	advertise     string
	advertiseFail bool
	lastCount     int
	countFailures int
}

const countFailuresToDrain = 2

func NewAnnouncer(m *Manager, cfg Config, lookup func(ctx context.Context, host string) ([]string, error), client *http.Client) *Announcer {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	if client == nil {
		client = proxylessClient()
	}
	return &Announcer{
		m: m, cfg: cfg, lookup: lookup, client: client, localAddr: localAddrToward, clientTo: clientTo, failing: map[string]bool{},
	}
}

func proxylessClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return &http.Client{Transport: t}
}

// clientTo dials target whatever host the URL names, so the certificate is checked against that name.
// One client per address: a shared pool would reuse one router's connection for every address of the name.
func clientTo(target string) *http.Client {
	d := &net.Dialer{Timeout: announceTimeout}
	return &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: announceTimeout,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return d.DialContext(ctx, network, target)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Run announces at once, then every interval and whenever the drain flag changes, until ctx ends.
func (a *Announcer) Run(ctx context.Context) {
	t := time.NewTicker(a.cfg.AnnounceInterval)
	defer t.Stop()
	for {
		a.AnnounceOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.m.drainWake:
		}
	}
}

func (a *Announcer) AnnounceOnce(ctx context.Context) { a.announce(ctx, false) }

// FinalDrain tells every router this node is draining, without touching the persisted flag.
func (a *Announcer) FinalDrain(ctx context.Context) { a.announce(ctx, true) }

func (a *Announcer) announce(ctx context.Context, forceDrain bool) {
	advertise, err := a.advertiseURL()
	if err != nil {
		return
	}
	sessions, counted := a.sessionCount(ctx)
	body, err := json.Marshal(api.NodeAnnouncement{
		Name: a.cfg.Node, URL: advertise, Sessions: sessions, Version: obs.Version,
		Draining: forceDrain || !counted || a.m.Draining(), Docker: a.m.EngineAvailable(), ClockWarning: a.cfg.ClockWarning,
	})
	if err != nil {
		slog.Warn("announce skipped: encoding failed", "error", err)
		return
	}
	var wg sync.WaitGroup
	for _, router := range a.cfg.Routers {
		r, err := parseRouter(router)
		if err != nil {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, announceTimeout)
		addrs, err := a.lookup(lctx, r.host)
		cancel()
		if err != nil || len(addrs) == 0 {
			if err == nil {
				err = fmt.Errorf("no addresses for %s", r.host)
			}
			a.record(router, err)
			continue
		}
		a.record(router, nil)
		for _, addr := range addrs {
			target := net.JoinHostPort(addr, r.port)
			client, endpoint := a.client, announceURL(target)
			if r.baseURL != "" {
				client, endpoint = a.clientTo(target), r.baseURL+api.AnnouncePath
			}
			wg.Add(1)
			obs.Go("announce "+target, func() {
				defer wg.Done()
				a.record(target, a.post(ctx, client, endpoint, body))
			})
		}
	}
	wg.Wait()
}

// advertiseURL derives the default URL on first use and retries each round until it succeeds.
func (a *Announcer) advertiseURL() (string, error) {
	if a.cfg.AdvertiseURL != "" {
		return a.cfg.AdvertiseURL, nil
	}
	a.mu.Lock()
	cached, failed := a.advertise, a.advertiseFail
	a.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	u, err := a.deriveAdvertiseURL()
	a.mu.Lock()
	a.advertiseFail = err != nil
	if err == nil {
		a.advertise = u
	}
	a.mu.Unlock()
	var dnsErr *net.DNSError
	switch {
	case err != nil && !failed && errors.As(err, &dnsErr):
		slog.Warn("announce waiting: the router name does not resolve yet; retrying at the next announce", "error", err)
	case err != nil && !failed:
		slog.Warn("announce skipped: cannot derive the advertise URL; set DAIV_SANDBOX_ADVERTISE_URL", "error", err)
	case err == nil:
		slog.Info("advertise URL derived", "url", u)
	}
	return u, err
}

func (a *Announcer) deriveAdvertiseURL() (string, error) {
	if len(a.cfg.Routers) == 0 {
		return "", errors.New("no routers configured")
	}
	_, port, err := net.SplitHostPort(a.cfg.Listen)
	if err != nil {
		return "", err
	}
	r, err := parseRouter(a.cfg.Routers[0])
	if err != nil {
		return "", err
	}
	host, err := a.localAddr(net.JoinHostPort(r.host, r.port))
	if err != nil {
		return "", err
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

// sessionCount returns the last known count when counting fails or is slow, and false from the second failed round
// in a row, so the node announces itself draining.
func (a *Announcer) sessionCount(ctx context.Context) (int, bool) {
	ctx, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	n, err := a.m.Count(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.countFailures++
		switch a.countFailures {
		case 1:
			slog.Warn("counting sessions failed; announcing the last count", "count", a.lastCount, "error", err)
		case countFailuresToDrain:
			slog.Warn("counting sessions failed again; announcing draining until it works again", "error", err)
		}
		return a.lastCount, a.countFailures < countFailuresToDrain
	}
	if a.countFailures > 0 {
		slog.Info("counting sessions works again")
	}
	a.countFailures, a.lastCount = 0, n
	return n, true
}

func (a *Announcer) post(ctx context.Context, client *http.Client, endpoint string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, announceTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", a.cfg.APIKey)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("router answered %d", resp.StatusCode)
	}
	return nil
}

func announceURL(hostport string) string {
	return "http://" + hostport + api.AnnouncePath
}

// record logs a failure once per address until it recovers, then a single recovery line.
func (a *Announcer) record(addr string, err error) {
	a.mu.Lock()
	was := a.failing[addr]
	a.failing[addr] = err != nil
	a.mu.Unlock()
	switch {
	case err != nil && !was:
		slog.Warn("announce failed", "router", addr, "error", err.Error())
	case err == nil && was:
		slog.Info("router reachable again", "router", addr)
	}
}
