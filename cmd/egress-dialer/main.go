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

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	defaultSocket = "/run/daiv-sandbox-dialer/dialer.sock"
	healthTimeout = 3 * time.Second
)

type options struct {
	socket      string
	dialTimeout time.Duration
	healthcheck bool
}

// parseArgs takes the flags before or after the healthcheck subcommand, so a check never starts a server.
func parseArgs(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("egress-dialer", flag.ContinueOnError)
	fs.StringVar(&o.socket, "socket", defaultSocket, "unix socket path")
	fs.DurationVar(&o.dialTimeout, "dial-timeout", 10*time.Second, "upstream connect timeout")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.Arg(0) == "healthcheck" {
		o.healthcheck = true
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return o, err
		}
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %q; usage: egress-dialer [-socket path] [-dial-timeout d] [healthcheck]", fs.Args())
	}
	return o, nil
}

func main() {
	o, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if o.healthcheck {
		os.Exit(obs.HealthcheckUnix(o.socket, healthTimeout))
	}
	if err := run(o.socket, o.dialTimeout); err != nil {
		slog.Error("egress-dialer stopped", "error", err)
		os.Exit(1)
	}
}

func run(socket string, timeout time.Duration) error {
	var r envcfg.Reader
	level := r.Level("DAIV_SANDBOX_LOG_LEVEL")
	if err := r.Err(); err != nil {
		return err
	}
	if _, err := obs.Setup(obs.Options{Service: "egress-dialer", Level: level}); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(socket), 0o755); err != nil {
		return err
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(socket, 0o660); err != nil {
		return err
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	obs.Go("close listener on signal", func() {
		<-sig
		ln.Close()
	})
	return dialer.Serve(ln, timeout)
}
