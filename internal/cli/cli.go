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

	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"time"

	"claude-hub/internal/agent"
	"claude-hub/internal/hub"
	"claude-hub/internal/wire"
)

const usage = `usage:
  claude-hub hub   [--http ADDR] [--agents unix:PATH|tcp:ADDR]... [--launch NAME=COMMAND]... [--vk VM]...
  claude-hub agent --hub unix:PATH|tcp:HOST:PORT|stdio [--name NAME] [--claude COMMAND] [--plugin-dir DIR]
  claude-hub vk    [--hub URL] [--name NAME] [--user USER] [--claude COMMAND] VM

The token comes from CLAUDE_HUB_TOKEN. The hub generates one if it is unset.
"vk" asks the running hub to start an agent inside the vk microVM. Without
--hub, it finds the hub through $XDG_RUNTIME_DIR/claude-hub.json.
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
	case "vk":
		err = runVK(ctx, args[1:])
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
	var agentAddrs, launches, vks multiFlag
	fs.Var(&vks, "vk", "VM: start an agent inside this vk microVM (repeatable)")
	fs.Var(&agentAddrs, "agents", "agent listener, unix:PATH or tcp:ADDR (repeatable)")
	fs.Var(&launches, "launch", "NAME=COMMAND: start an agent that speaks on its stdio (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	token := os.Getenv("CLAUDE_HUB_TOKEN")
	if token == "" {
		token = hub.NewToken()
	}
	h := hub.New(hub.Config{Token: token, Context: ctx})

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
	for _, vm := range vks {
		go func() {
			if _, err := h.AddVK(hub.VKOptions{VM: vm}); err != nil && ctx.Err() == nil {
				log.Printf("--vk %s: %v", vm, err)
			}
		}()
	}

	ln, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		return err
	}
	defer writeHubFile(hubInfo{URL: "http://" + guiHost(ln.Addr()), Token: token})()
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
	if !ok {
		return a.String()
	}
	if t.IP.IsLoopback() || t.IP.IsUnspecified() {
		return fmt.Sprintf("localhost:%d", t.Port)
	}
	return a.String()
}

func runAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	hubAddr := fs.String("hub", "", "hub address: unix:PATH, tcp:HOST:PORT or stdio")
	name := fs.String("name", "", "agent name (default: host name)")
	claude := fs.String("claude", "claude", "command that runs claude, split on spaces (may be a sandbox wrapper)")
	pluginDir := fs.String("plugin-dir", "", "where to write the plugin that claude loads (default: a temporary directory)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := agent.Config{Name: *name, Token: os.Getenv("CLAUDE_HUB_TOKEN"), Claude: strings.Fields(*claude), PluginDir: *pluginDir}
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

// hubInfo is how a command on the host finds the running hub.
type hubInfo struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// hubFilePath is where the hub writes its hubInfo, or "" without XDG_RUNTIME_DIR.
func hubFilePath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "claude-hub.json")
}

// writeHubFile writes the hub file (it holds the token: mode 0600) and
// returns the function that removes it, unless another hub replaced it.
func writeHubFile(info hubInfo) (remove func()) {
	path := hubFilePath()
	if path == "" {
		return func() {}
	}
	data, _ := json.Marshal(info)
	_ = os.Remove(path)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		log.Printf("hub file: %v", err)
		return func() {}
	}
	return func() {
		if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, data) {
			_ = os.Remove(path)
		}
	}
}

func runVK(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("vk", flag.ContinueOnError)
	hubURL := fs.String("hub", "", "hub URL, with the token in CLAUDE_HUB_TOKEN (default: the hub in $XDG_RUNTIME_DIR/claude-hub.json)")
	var o hub.VKOptions
	fs.StringVar(&o.Name, "name", "", "agent name (default: the VM)")
	fs.StringVar(&o.User, "user", "", "guest user that runs the agent (default: the one of `vk exec`)")
	fs.StringVar(&o.Claude, "claude", "", "command that runs claude in the VM (default: claude)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("vk: want exactly one VM, after the options")
	}
	o.VM = fs.Arg(0)

	info := hubInfo{URL: *hubURL, Token: os.Getenv("CLAUDE_HUB_TOKEN")}
	if info.URL == "" {
		data, err := os.ReadFile(hubFilePath())
		if err != nil {
			return fmt.Errorf("no running hub found (%v): start one, or use --hub URL and CLAUDE_HUB_TOKEN", err)
		}
		if err := json.Unmarshal(data, &info); err != nil {
			return fmt.Errorf("%s: %w", hubFilePath(), err)
		}
	}

	body, _ := json.Marshal(o)
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(info.URL, "/")+"/api/vk", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	// The hub copies the binary into the VM and waits for the agent.
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub: %s", strings.TrimSpace(string(answer)))
	}
	var res struct {
		Agent string `json:"agent"`
	}
	_ = json.Unmarshal(answer, &res)
	fmt.Printf("agent %q connected\n", res.Agent)
	return nil
}
