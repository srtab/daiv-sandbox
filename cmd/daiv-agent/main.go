package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/srtab/daiv-sandbox/internal/agent"
	"github.com/srtab/daiv-sandbox/internal/wire"
)

const (
	defaultSocketDir = "/run/daiv-agent"
	usage            = "usage: daiv-agent init [--socket-dir DIR] [--workspace DIR] [--egress-listen ADDR] [--browser] [--socks-listen ADDR] [--prune-dirs A,B] [--docker]\n" +
		"       daiv-agent init --engine-socket PATH [--egress-listen ADDR] -- DOCKERD [ARG...]\n" +
		"       daiv-agent attach [--socket-dir DIR]\n"
)

func main() {
	log.SetPrefix("daiv-agent: ")
	if agent.IsRunc(os.Args[0]) {
		os.Exit(agent.Runc(os.Args))
	}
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return agent.New(parseInit(args)).Run(ctx)
}

func parseInit(args []string) agent.Config {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	socketDir := fs.String("socket-dir", defaultSocketDir, "directory for the attach socket and seed marker")
	workspace := fs.String("workspace", agent.LogicalRoot, "workspace root")
	egress := fs.String("egress-listen", fmt.Sprintf("127.0.0.1:%d", wire.EgressPort), "address of the egress listener")
	browser := fs.Bool("browser", false, "browser mode: serve ping and dial, and a SOCKS5 proxy instead of the egress listener")
	socks := fs.String("socks-listen", "127.0.0.1:39223", "address of the SOCKS5 listener in browser mode")
	prune := fs.String("prune-dirs", "", "comma-separated directory names fs listing, glob and grep prune; empty = built-in list")
	docker := fs.Bool("docker", false, "serve the session engine's Docker API on docker.sock and its published ports on localhost")
	engine := fs.String("engine-socket", "", "engine mode: run the command given after the flags and serve the Docker API it listens for here")
	_ = fs.Parse(args)

	cfg := agent.Config{SocketDir: *socketDir, WorkspaceRoot: *workspace, EgressListen: *egress, Browser: *browser, SocksListen: *socks}
	cfg.Docker, cfg.EngineSocket = *docker, *engine
	if *engine != "" {
		cfg.EngineCommand = fs.Args()
	}
	if *prune != "" {
		cfg.Prune = strings.Split(*prune, ",")
	}
	return cfg
}

func runAttach(args []string) error {
	fs := flag.NewFlagSet("attach", flag.ExitOnError)
	socketDir := fs.String("socket-dir", defaultSocketDir, "directory of the attach socket")
	_ = fs.Parse(args)
	return agent.Attach(*socketDir, os.Stdin, os.Stdout)
}
