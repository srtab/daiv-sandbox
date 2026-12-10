package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/driver"
	"github.com/srtab/daiv-sandbox/internal/driver/docker"
	"github.com/srtab/daiv-sandbox/internal/egress"
	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/node"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	agentBinaryPath   = "/usr/local/lib/daiv-sandbox/daiv-agent"
	agentFileName     = "daiv-agent"
	mountInfoPath     = "/proc/self/mountinfo"
	readHeaderTimeout = 30 * time.Second
	shutdownTimeout   = 30 * time.Second
	healthTimeout     = 3 * time.Second
	drainTimeout      = 5 * time.Second
	statusTimeout     = 5 * time.Second
)

func subcommand(args []string) int {
	var r envcfg.Reader
	listen := r.Listen()
	if err := r.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch {
	case len(args) == 1 && args[0] == "healthcheck":
		return obs.HealthcheckHTTP(obs.LocalURL(listen, "/-/health/"), healthTimeout)
	case len(args) == 1 && args[0] == "status":
		return obs.NodeStatus(obs.LocalURL(listen, ""), os.Stdout, statusTimeout)
	case len(args) == 2 && args[0] == "drain" && (args[1] == "on" || args[1] == "off"):
		key := r.Secret("DAIV_SANDBOX_API_KEY")
		if err := r.Err(); err != nil || key == "" {
			fmt.Fprintln(os.Stderr, "drain: DAIV_SANDBOX_API_KEY (or _FILE) must be set", err)
			return 1
		}
		return obs.SetDrain(obs.LocalURL(listen, ""), key, args[1] == "on", drainTimeout)
	}
	fmt.Fprintln(os.Stderr, "usage: sandboxd [healthcheck | status | drain on|off]")
	return 2
}

func main() {
	if len(os.Args) > 1 {
		os.Exit(subcommand(os.Args[1:]))
	}
	cfg, used, err := node.LoadConfigUsed()
	if err != nil {
		slog.Error("sandboxd stopped", "error", err)
		os.Exit(1)
	}
	flush, err := obs.Setup(obs.Options{
		Service: "sandboxd", Level: cfg.LogLevel, SentryDSN: cfg.SentryDSN, Environment: cfg.Environment,
		TracesSampleRate: cfg.SentryTracesSampleRate, SendDefaultPII: cfg.SentrySendDefaultPII,
	})
	if err != nil {
		slog.Error("sandboxd stopped", "error", err)
		os.Exit(1)
	}
	node.WarnUnused(used)
	err = run(cfg)
	if err != nil {
		slog.Error("sandboxd stopped", "error", err)
	}
	flush()
	if err != nil {
		os.Exit(1)
	}
}

func run(cfg node.Config) error {
	store, err := egress.OpenStore(filepath.Join(cfg.StateDir, "egress.json"))
	if err != nil {
		return err
	}
	proxy, err := newProxy(cfg, store)
	if err != nil {
		return err
	}
	d, err := docker.New(docker.Options{
		CallTimeout: cfg.DockerTimeout, PullTimeout: cfg.ImagePullTimeout, DockerConfig: cfg.DockerConfig,
	})
	if err != nil {
		return err
	}
	defer d.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := claimNode(ctx, &cfg, d); err != nil {
		return err
	}

	bin, err := os.ReadFile(agentBinaryPath)
	if err != nil {
		return fmt.Errorf("agent binary: %w", err)
	}
	cfg.AgentBinary = bin
	registered, err := d.Runtimes(ctx)
	if err != nil {
		return err
	}
	var runtimeWarning string
	if cfg.Runtime, runtimeWarning, err = node.ResolveRuntime(cfg.Runtime, registered); err != nil {
		return err
	}
	slog.Info("runtime", "runtime", cfg.Runtime)
	if runtimeWarning != "" {
		slog.Warn("runtime warning", "detail", runtimeWarning)
	}
	cfg.Clocksource, cfg.ClockWarning = node.CheckClock(cfg.Runtime)
	if cfg.ClockWarning != "" {
		slog.Warn("clock warning", "detail", cfg.ClockWarning)
	}
	if cfg.AgentDelivery == node.DeliveryVolume {
		sum := sha256.Sum256(bin)
		if cfg.AgentVolume, err = d.EnsureAgent(ctx, hex.EncodeToString(sum[:])[:16], map[string][]byte{agentFileName: bin}); err != nil {
			return fmt.Errorf("agent volume: %w", err)
		}
	}

	m := node.NewManager(cfg, d, store, proxy)
	obs.Go("probe browser image", func() { m.ProbeBrowserImage(ctx) })
	startReaper(ctx, cfg, m)
	var announcer *node.Announcer
	if len(cfg.Routers) > 0 {
		announcer = node.NewAnnouncer(m, cfg, nil, &http.Client{})
		obs.Go("announce", func() { announcer.Run(ctx) })
		slog.Info("announcing", "routers", cfg.Routers, "url", cmp.Or(cfg.AdvertiseURL, "derived on the first announcement"),
			"interval", cfg.AnnounceInterval)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           obs.AccessLog(obs.Recover(node.NewHandler(m, cfg))),
		ReadHeaderTimeout: readHeaderTimeout,
	}
	served := make(chan error, 1)
	obs.Go("serve http", func() { served <- obs.Safe("serve http", srv.ListenAndServe) })
	slog.Info("listening", "node", cfg.Node, "version", obs.Version, "addr", cfg.Listen)

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	if announcer != nil {
		fctx, fcancel := context.WithTimeout(context.Background(), node.FinalDrainTimeout)
		announcer.FinalDrain(fctx)
		fcancel()
	}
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

func claimNode(ctx context.Context, cfg *node.Config, d driver.Driver) error {
	daemon, err := d.DaemonName(ctx)
	if err != nil {
		return err
	}
	defaultNode := node.DefaultNodeName(daemon)
	if cfg.Node == "" {
		cfg.Node = defaultNode
	}
	if err := cfg.ValidateNode(); err != nil {
		return err
	}
	f, err := os.Open(mountInfoPath)
	if err != nil {
		slog.Debug("not checking for another sandboxd: no mountinfo", "error", err)
		return nil
	}
	defer f.Close()
	selfID, ok := node.SelfContainerID(f)
	if !ok {
		slog.Debug("not checking for another sandboxd: not running in a container")
		return nil
	}
	others, err := d.ListNodeServices(ctx)
	if err != nil {
		return err
	}
	return node.CheckSingle(selfID, cfg.Node, defaultNode, others)
}

func startReaper(ctx context.Context, cfg node.Config, m *node.Manager) {
	if !cfg.ReaperEnabled {
		slog.Info("reaper disabled", "DAIV_SANDBOX_REAPER_ENABLED", false)
		return
	}
	slog.Info("reaper enabled", "enabled", true, "interval", cfg.ReaperInterval, "session_grace", cfg.SessionGrace,
		"max_stopped", cfg.MaxStopped, "running_max_idle", cfg.RunningMaxIdle)
	obs.Go("reaper", func() { m.RunReaper(ctx) })
}

func newProxy(cfg node.Config, store *egress.Store) (*egress.Proxy, error) {
	if cfg.CACertFile == "" {
		return nil, nil
	}
	if cfg.DialerSocket == "" {
		return nil, errors.New("DAIV_SANDBOX_DIALER_SOCKET is required when the egress CA is set")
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
	dial := dialer.NewClient(func(ctx context.Context) (io.ReadWriteCloser, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", cfg.DialerSocket)
	}).Dial
	return egress.NewProxy(store, certPEM, keyPEM, dial, extraRoots)
}
