package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/internal/api"
	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/obs"
	"github.com/srtab/daiv-sandbox/internal/router"
)

const (
	readHeaderTimeout = 30 * time.Second
	shutdownTimeout   = 30 * time.Second
	healthTimeout     = 3 * time.Second
)

func subcommand(args []string, stderr io.Writer) int {
	if !slices.Equal(args, []string{"healthcheck"}) {
		fmt.Fprintln(stderr, "usage: router [healthcheck]")
		return 2
	}
	addr, err := envcfg.ListenAddr()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return obs.HealthcheckHTTP(obs.LocalURL(addr, "/-/health/"), healthTimeout)
}

func main() {
	if len(os.Args) > 1 {
		os.Exit(subcommand(os.Args[1:], os.Stderr))
	}
	cfg, used, err := router.LoadConfigUsed()
	if err != nil {
		slog.Error("router stopped", "error", err)
		os.Exit(1)
	}
	flush, err := obs.Setup(obs.Options{
		Service: "router", Level: cfg.LogLevel, SentryDSN: cfg.SentryDSN, Environment: cfg.Environment,
		TracesSampleRate: cfg.SentryTracesSampleRate, SendDefaultPII: cfg.SentrySendDefaultPII,
	})
	if err != nil {
		slog.Error("router stopped", "error", err)
		os.Exit(1)
	}
	router.WarnUnused(used)
	err = run(cfg)
	if err != nil {
		slog.Error("router stopped", "error", err)
	}
	flush()
	if err != nil {
		os.Exit(1)
	}
}

func run(cfg router.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	srv := &http.Server{Addr: cfg.Listen, Handler: obs.AccessLogQuiet(obs.Recover(router.NewHandler(cfg)), api.AnnouncePath), ReadHeaderTimeout: readHeaderTimeout}
	errc := make(chan error, 1)
	obs.Go("serve http", func() { errc <- obs.Safe("serve http", srv.ListenAndServe) })
	slog.Info("listening", "version", obs.Version, "addr", cfg.Listen)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
