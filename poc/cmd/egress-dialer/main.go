package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/dialer"
	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

const (
	defaultSocket = "/run/poc-dialer/dialer.sock"
	healthTimeout = 3 * time.Second
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		os.Exit(obs.HealthcheckUnix(defaultSocket, healthTimeout))
	}
	if err := run(); err != nil {
		slog.Error("egress-dialer stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	socket := flag.String("socket", defaultSocket, "unix socket path")
	timeout := flag.Duration("dial-timeout", 10*time.Second, "upstream connect timeout")
	flag.Parse()

	level, err := obs.ParseLevel(os.Getenv("POC_LOG_LEVEL"))
	if err != nil {
		return fmt.Errorf("POC_LOG_LEVEL: %w", err)
	}
	if _, err := obs.Setup(obs.Options{Service: "egress-dialer", Level: level}); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(*socket), 0o755); err != nil {
		return err
	}
	if err := os.Remove(*socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	ln, err := net.Listen("unix", *socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(*socket, 0o660); err != nil {
		return err
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	obs.Go("close listener on signal", func() {
		<-sig
		ln.Close()
	})
	return dialer.Serve(ln, *timeout)
}
