package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/dialer"
	"github.com/srtab/daiv-sandbox/poc/internal/driver/docker"
	"github.com/srtab/daiv-sandbox/poc/internal/egress"
	"github.com/srtab/daiv-sandbox/poc/internal/node"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

const (
	agentBinaryPath   = "/usr/local/lib/poc/daiv-agent"
	agentFileName     = "daiv-agent"
	readHeaderTimeout = 30 * time.Second
	shutdownTimeout   = 30 * time.Second
)

func main() {
	log.SetPrefix("sandboxd: ")
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := node.LoadConfig()
	if err != nil {
		return err
	}
	store, err := egress.OpenStore(filepath.Join(cfg.StateDir, "egress.json"))
	if err != nil {
		return err
	}
	proxy, err := newProxy(cfg, store)
	if err != nil {
		return err
	}
	d, err := docker.New()
	if err != nil {
		return err
	}
	defer d.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	bin, err := os.ReadFile(agentBinaryPath)
	if err != nil {
		return fmt.Errorf("agent binary: %w", err)
	}
	cfg.AgentBinary = bin
	cfg.Clocksource, cfg.ClockWarning = node.CheckClock(cfg.Runtime)
	if cfg.ClockWarning != "" {
		log.Printf("node: %s", cfg.ClockWarning)
	}
	if cfg.AgentDelivery == node.DeliveryVolume {
		sum := sha256.Sum256(bin)
		if cfg.AgentVolume, err = d.EnsureAgent(ctx, hex.EncodeToString(sum[:])[:16], map[string][]byte{agentFileName: bin}); err != nil {
			return fmt.Errorf("agent volume: %w", err)
		}
	}

	m := node.NewManager(cfg, d, store, proxy)
	go m.ProbeBrowserImage(ctx)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           node.NewHandler(m, cfg),
		ReadHeaderTimeout: readHeaderTimeout,
	}
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	log.Printf("node %s (%s) listening on %s", cfg.Node, obs.Version, cfg.Listen)

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	log.Print("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newProxy(cfg node.Config, store *egress.Store) (*egress.Proxy, error) {
	if cfg.CACertFile == "" {
		return nil, nil
	}
	if cfg.DialerSocket == "" {
		return nil, errors.New("POC_DIALER_SOCKET is required when the egress CA is set")
	}
	certPEM, err := os.ReadFile(cfg.CACertFile)
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(cfg.CAKeyFile)
	if err != nil {
		return nil, err
	}
	var extraRoots []byte
	if cfg.UpstreamExtraCAFile != "" {
		if extraRoots, err = os.ReadFile(cfg.UpstreamExtraCAFile); err != nil {
			return nil, err
		}
	}
	dial := func(ctx context.Context, hostport string) (net.Conn, error) {
		return dialer.Dial(ctx, cfg.DialerSocket, hostport)
	}
	return egress.NewProxy(store, certPEM, keyPEM, dial, extraRoots)
}
