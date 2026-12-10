package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/envcfg"
	"github.com/srtab/daiv-sandbox/internal/obs"
)

type options struct {
	mode        string
	dialTimeout time.Duration
}

func parseArgs(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("egress-dialer", flag.ContinueOnError)
	fs.DurationVar(&o.dialTimeout, "dial-timeout", 10*time.Second, "upstream connect timeout")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	o.mode = "wait"
	if fs.NArg() > 0 {
		switch fs.Arg(0) {
		case "wait", "link", "healthcheck":
			o.mode = fs.Arg(0)
		}
		if o.mode == "wait" && fs.Arg(0) != "wait" {
			return o, fmt.Errorf("unknown command %q; usage: egress-dialer [-dial-timeout d] [wait|link|healthcheck]", fs.Arg(0))
		}
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return o, err
		}
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %q; usage: egress-dialer [-dial-timeout d] [wait|link|healthcheck]", fs.Args())
	}
	return o, nil
}

func main() {
	o, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if o.mode == "healthcheck" {
		os.Exit(0)
	}
	if o.mode == "wait" {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		return
	}
	if err := serveLink(o.dialTimeout); err != nil {
		slog.Error("egress-dialer stopped", "error", err)
		os.Exit(1)
	}
}

type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return os.Stdin.Close() }

// stdout is the link, so logs go to stderr only.
func serveLink(timeout time.Duration) error {
	var r envcfg.Reader
	level := r.Level("DAIV_SANDBOX_LOG_LEVEL")
	if err := r.Err(); err != nil {
		return err
	}
	if _, err := obs.Setup(obs.Options{Service: "egress-dialer", Level: level}); err != nil {
		return err
	}
	return dialer.ServeLink(stdio{}, timeout)
}
