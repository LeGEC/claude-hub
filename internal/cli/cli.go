// Package cli implements the claude-hub command line: the hub and agent subcommands.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"claude-hub/internal/agent"
	"claude-hub/internal/hub"
	"claude-hub/internal/wire"
)

const usage = `usage:
  claude-hub hub   [--http ADDR] [--agents unix:PATH|tcp:ADDR]... [--launch NAME=COMMAND]...
  claude-hub agent --hub unix:PATH|tcp:HOST:PORT|stdio [--name NAME] [--claude COMMAND]

The token comes from CLAUDE_HUB_TOKEN. The hub generates one if it is unset.
`

// Main runs the command line and returns the exit code.
func Main(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch args[0] {
	case "hub":
		err = runHub(ctx, args[1:])
	case "agent":
		err = runAgent(ctx, args[1:])
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		fmt.Fprintln(os.Stderr, "claude-hub:", err)
		return 1
	}
	return 0
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// splitAddr parses "unix:PATH" or "tcp:ADDR".
func splitAddr(s string) (network, addr string, err error) {
	network, addr, ok := strings.Cut(s, ":")
	if !ok || (network != "unix" && network != "tcp") || addr == "" {
		return "", "", fmt.Errorf("bad address %q: want unix:PATH or tcp:HOST:PORT", s)
	}
	return network, addr, nil
}

func runHub(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	httpAddr := fs.String("http", "127.0.0.1:8765", "GUI and API listen address")
	var agentAddrs, launches multiFlag
	fs.Var(&agentAddrs, "agents", "agent listener, unix:PATH or tcp:ADDR (repeatable)")
	fs.Var(&launches, "launch", "NAME=COMMAND: start an agent that speaks on its stdio (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	token := os.Getenv("CLAUDE_HUB_TOKEN")
	if token == "" {
		token = hub.NewToken()
	}
	h := hub.New(hub.Config{Token: token})

	for _, a := range agentAddrs {
		network, addr, err := splitAddr(a)
		if err != nil {
			return err
		}
		if network == "unix" {
			_ = os.Remove(addr)
		}
		ln, err := net.Listen(network, addr)
		if err != nil {
			return err
		}
		if network == "unix" {
			_ = os.Chmod(addr, 0o600)
		}
		defer ln.Close()
		log.Printf("agents: listening on %s", a)
		go func() { _ = h.ServeAgents(ln) }()
	}
	for _, l := range launches {
		name, command, ok := strings.Cut(l, "=")
		if !ok || name == "" || strings.TrimSpace(command) == "" {
			return fmt.Errorf("bad --launch %q: want NAME=COMMAND", l)
		}
		go func() {
			if err := h.Launch(ctx, name, strings.Fields(command)); err != nil && ctx.Err() == nil {
				log.Printf("launched agent %q: %v", name, err)
			}
		}()
	}

	ln, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h.Handler()}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	fmt.Fprintf(os.Stderr, "claude-hub: GUI at http://%s/?token=%s\n", guiHost(ln.Addr()), token)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func guiHost(a net.Addr) string {
	t, ok := a.(*net.TCPAddr)
	if !ok || t.IP.IsUnspecified() {
		return a.String()
	}
	if t.IP.IsLoopback() {
		return fmt.Sprintf("localhost:%d", t.Port)
	}
	return a.String()
}

func runAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	hubAddr := fs.String("hub", "", "hub address: unix:PATH, tcp:HOST:PORT or stdio")
	name := fs.String("name", "", "agent name (default: host name)")
	claude := fs.String("claude", "claude", "command that runs claude, split on spaces (may be a sandbox wrapper)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := agent.Config{Name: *name, Token: os.Getenv("CLAUDE_HUB_TOKEN"), Claude: strings.Fields(*claude)}
	if cfg.Name == "" {
		cfg.Name, _ = os.Hostname()
	}
	a := agent.New(cfg)
	if *hubAddr == "stdio" {
		// stdout carries the protocol; claude's stderr goes to our stderr.
		// The end of the stream ends the agent: nothing can connect again.
		defer a.Close()
		return a.Serve(ctx, wire.NewConn(os.Stdin, os.Stdout, os.Stdin))
	}
	network, addr, err := splitAddr(*hubAddr)
	if err != nil {
		return err
	}
	return a.Run(ctx, func() (*wire.Conn, error) {
		c, err := net.Dial(network, addr)
		if err != nil {
			return nil, err
		}
		return wire.NewConn(c, c, c), nil
	})
}
