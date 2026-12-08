package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/srtab/daiv-sandbox/poc/internal/agent"
	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const (
	defaultSocketDir = "/run/daiv-agent"
	usage            = "usage: daiv-agent init [--socket-dir DIR] [--workspace DIR] [--egress-listen ADDR] [--browser] [--socks-listen ADDR]\n" +
		"       daiv-agent attach [--socket-dir DIR]\n"
)

func main() {
	log.SetPrefix("daiv-agent: ")
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = runInit(os.Args[2:])
	case "attach":
		err = runAttach(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	socketDir := fs.String("socket-dir", defaultSocketDir, "directory for the attach socket and seed marker")
	workspace := fs.String("workspace", agent.LogicalRoot, "workspace root")
	egress := fs.String("egress-listen", fmt.Sprintf("127.0.0.1:%d", wire.EgressPort), "address of the egress listener")
	browser := fs.Bool("browser", false, "browser mode: serve ping and dial, and a SOCKS5 proxy instead of the egress listener")
	socks := fs.String("socks-listen", "127.0.0.1:39223", "address of the SOCKS5 listener in browser mode")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return agent.New(agent.Config{SocketDir: *socketDir, WorkspaceRoot: *workspace, EgressListen: *egress, Browser: *browser, SocksListen: *socks}).Run(ctx)
}

func runAttach(args []string) error {
	fs := flag.NewFlagSet("attach", flag.ExitOnError)
	socketDir := fs.String("socket-dir", defaultSocketDir, "directory of the attach socket")
	_ = fs.Parse(args)
	return agent.Attach(*socketDir, os.Stdin, os.Stdout)
}
