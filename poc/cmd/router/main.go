package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/api"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
	"github.com/srtab/daiv-sandbox/poc/internal/router"
)

const (
	readHeaderTimeout = 30 * time.Second
	shutdownTimeout   = 30 * time.Second
	healthTimeout     = 3 * time.Second
)

func listenAddr() string {
	if v := os.Getenv("POC_LISTEN"); v != "" {
		return v
	}
	return router.DefaultListen
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		os.Exit(obs.HealthcheckHTTP(obs.LocalURL(listenAddr(), "/-/health/"), healthTimeout))
	}
	cfg, err := router.LoadConfig()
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
