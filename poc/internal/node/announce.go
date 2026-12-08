package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

const announceTimeout = 2 * time.Second

type Announcer struct {
	m      *Manager
	cfg    Config
	lookup func(ctx context.Context, host string) ([]string, error)
	client *http.Client

	mu      sync.Mutex
	failing map[string]bool
}

func NewAnnouncer(m *Manager, cfg Config, lookup func(ctx context.Context, host string) ([]string, error), client *http.Client) *Announcer {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Announcer{m: m, cfg: cfg, lookup: lookup, client: client, failing: map[string]bool{}}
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
	sessions, err := a.m.Count(ctx)
	if err != nil && !forceDrain {
		slog.Warn("announce skipped: counting sessions failed", "error", err)
		return
	}
	body, err := json.Marshal(api.NodeAnnouncement{
		Name: a.cfg.Node, URL: a.cfg.AdvertiseURL, Sessions: sessions, Version: obs.Version,
		Draining: forceDrain || a.m.Draining(), ClockWarning: a.cfg.ClockWarning,
	})
	if err != nil {
		slog.Warn("announce skipped: encoding failed", "error", err)
		return
	}
	var wg sync.WaitGroup
	for _, router := range a.cfg.Routers {
		host, port, err := net.SplitHostPort(router)
		if err != nil {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, announceTimeout)
		addrs, err := a.lookup(lctx, host)
		cancel()
		if err != nil || len(addrs) == 0 {
			if err == nil {
				err = fmt.Errorf("no addresses for %s", host)
			}
			a.record(router, err)
			continue
		}
		a.record(router, nil)
		for _, addr := range addrs {
			target := net.JoinHostPort(addr, port)
			wg.Add(1)
			obs.Go("announce "+target, func() {
				defer wg.Done()
				a.record(target, a.post(ctx, target, body))
			})
		}
	}
	wg.Wait()
}

func (a *Announcer) post(ctx context.Context, target string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, announceTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, announceURL(target), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", a.cfg.APIKey)
	resp, err := a.client.Do(req)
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
