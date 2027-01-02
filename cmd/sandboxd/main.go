package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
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

func subcommand(args []string, stderr io.Writer) int {
	var r envcfg.Reader
	listen := r.Listen()
	if err := r.Err(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch {
	case len(args) == 1 && args[0] == "healthcheck":
		return obs.HealthcheckHTTP(obs.LocalURL(listen, "/-/health/"), healthTimeout)
	case len(args) == 1 && args[0] == "status":
		return obs.NodeStatus(obs.LocalURL(listen, ""), os.Stdout, statusTimeout)
	case len(args) == 2 && args[0] == "drain" && (args[1] == "on" || args[1] == "off"):
		key := r.Secret("DAIV_SANDBOX_API_KEY")
		if err := r.Err(); err != nil {
			fmt.Fprintln(stderr, "drain:", err)
			return 1
		}
		if key == "" {
			fmt.Fprintln(stderr, "drain: DAIV_SANDBOX_API_KEY (or _FILE) must be set")
			return 1
		}
		return obs.SetDrain(obs.LocalURL(listen, ""), key, args[1] == "on", drainTimeout)
	}
	fmt.Fprintln(stderr, "usage: sandboxd [healthcheck | status | drain on|off]")
	return 2
}

func main() {
	if len(os.Args) > 1 {
		os.Exit(subcommand(os.Args[1:], os.Stderr))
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
	d, err := docker.New(docker.Options{
		CallTimeout: cfg.DockerTimeout, PullTimeout: cfg.ImagePullTimeout, DockerConfig: cfg.DockerConfig,
	})
	if err != nil {
		return err
	}
	defer d.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	selfID := selfContainerID()
	if err := claimNode(ctx, &cfg, d, selfID); err != nil {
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
	if cfg.EngineRuntime != "" {
		command, args, err := d.RuntimeCommand(ctx, cfg.EngineRuntime)
		if err != nil {
			return err
		}
		warning, err := node.CheckEngineRuntime(cfg.EngineRuntime, command, args)
		if err != nil {
			return err
		}
		if err := d.CheckEngineDaemon(ctx); err != nil {
			return err
		}
		if warning != "" {
			slog.Warn("engine runtime warning", "detail", warning)
		}
		slog.Info("docker engines enabled", "runtime", cfg.EngineRuntime, "image", cfg.EngineImage)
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

	proxy, err := newProxy(ctx, cfg, store, d, selfID)
	if err != nil {
		return err
	}
	m := node.NewManager(cfg, d, store, proxy)
	obs.Go("probe browser image", func() { m.ProbeBrowserImage(ctx) })
	if m.EngineAvailable() {
		obs.Go("pull engine image", func() { m.PullEngineImage(ctx) })
	}
	startReaper(ctx, cfg, m)
	var announcer *node.Announcer
	if len(cfg.Routers) > 0 {
		node.WarnPlainHTTP(cfg)
		announcer = node.NewAnnouncer(m, cfg, nil, nil)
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

func selfContainerID() string {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		slog.Debug("no mountinfo: sandboxd runs outside a container", "error", err)
		return ""
	}
	defer f.Close()
	id, _ := node.SelfContainerID(f)
	return id
}

func claimNode(ctx context.Context, cfg *node.Config, d driver.Driver, selfID string) error {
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
	if selfID == "" {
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

func newProxy(ctx context.Context, cfg node.Config, store *egress.Store, d driver.Driver, selfID string) (*egress.Proxy, error) {
	if cfg.CACertFile == "" {
		return nil, nil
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
	sup, err := node.StartDialer(ctx, d, cfg, selfID)
	if err != nil {
		return nil, err
	}
	log.SetOutput(egress.DropUnsolicited(log.Writer()))
	return egress.NewProxy(store, certPEM, keyPEM, dialer.NewClient(sup.Open).Dial, extraRoots)
}
