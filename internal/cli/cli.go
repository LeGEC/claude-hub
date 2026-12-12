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
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"path/filepath"
	"time"

	"claude-hub/internal/agent"
	"claude-hub/internal/build"
	"claude-hub/internal/handoff"
	"claude-hub/internal/hub"
	"claude-hub/internal/wire"
)

const usage = `usage:
  claude-hub hub   [--http ADDR] [--https ADDR] [--tls-cert FILE --tls-key FILE] [--log FILE|stdout|stderr]
                   [--agents unix:PATH|tcp:ADDR|tls:ADDR|tls+unix:PATH]... [--launch NAME=COMMAND]... [--vk VM]... [--control PATH]
                   [--orphan-timeout D] [--allow-self-upgrade] [--vk-allow-self-upgrade] [--upgrade-from PATH] [--previous PATH] [--probation D] [--check]
  claude-hub agent --hub unix:PATH|tcp:HOST:PORT|tls:HOST:PORT|tls+unix:PATH|stdio [--hub-cert FILE] [--name NAME] [--claude COMMAND] [--plugin-dir DIR]
                   [--orphan-timeout D] [--state-dir DIR] [--allow-self-upgrade]
  claude-hub vk    [--hub URL] [--name NAME] [--user USER] [--claude COMMAND] [--orphan-timeout D] [--allow-self-upgrade] VM
  claude-hub vk    [--hub URL] [--name NAME] --stop VM
  claude-hub upgrade [--hub URL] [--agent NAME | --revert]
  claude-hub version
Each command but version also takes [--config-file PATH | --no-config].

The configuration file is --config-file, else the first that exists of
$XDG_CONFIG_HOME/claude-hub/claude-hub.toml (default
~/.config/claude-hub/claude-hub.toml) and /etc/claude-hub/claude-hub.toml;
--no-config reads none. It holds a token and a [hub] section, whose keys
are the options of "hub" (without --), and token, the hub's own. An option
of the command line wins, but a repeatable one (--agents, --launch, --vk)
adds to the values of the file:

  token = "..."
  [hub]
  http = "127.0.0.1:8765"
  agents = ["unix:/run/user/1000/claude-hub.sock"]
  allow-self-upgrade = true

The hub serves the GUI over HTTPS with --https, and the agents in TLS on the
tls: and tls+unix: listeners, with the certificate of --tls-cert, else a
self-signed one that it generates once in $XDG_CONFIG_HOME/claude-hub
(hub.crt, hub.key). An agent trusts the hub's certificate if it is the one
of --hub-cert (default: that hub.crt, if it exists), or if a CA of that
file or of the system signed it for the host name.

The token comes from CLAUDE_HUB_TOKEN, else from the configuration file
([hub] token, then token, for the hub). The hub takes the one of the hub file
($XDG_RUNTIME_DIR/claude-hub.json), or generates one, if it has none.
A new hub takes over the listeners of the hub that runs on the same control
socket (default $XDG_RUNTIME_DIR/claude-hub.ctl), if it has its token.
"vk" asks the running hub to start an agent inside the vk microVM. Without
--hub, it finds the hub through $XDG_RUNTIME_DIR/claude-hub.json.
An agent with "--hub stdio" keeps its sessions in a daemon, which outlives
the hub: the next hub attaches to it again. "vk --stop" ends it, and so
does --orphan-timeout (default 30m with stdio) with no hub.
"upgrade" asks the running hub, if it runs with --allow-self-upgrade, to
start the binary of its --upgrade-from
(default: its own path, for a build in place) with its own options; the new
hub takes over. Before, the hub keeps its own binary in --previous (default:
claude-hub/hub-previous in the user cache directory): "upgrade --revert"
goes back to that build. "hub --check" only checks the options. "upgrade --agent"
makes an agent become the hub's build in place, with its sessions: the hub
sends its binary if the agent does not have it. An agent accepts that only
with --allow-self-upgrade (the agents in vk microVMs: with the hub's
--vk-allow-self-upgrade, or with the one of "vk").
An agent keeps its session logs, and the binaries that the hub sends, in
--state-dir (default: claude-hub in the user cache directory), and shows
the logs again, exited, after a restart.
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
	case "upgrade":
		err = runUpgrade(ctx, args[1:])
	case "version":
		hash, _ := build.Hash()
		fmt.Printf("claude-hub build %s protocol %d\n", hash, wire.Version)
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

// splitAddr parses "unix:PATH", "tcp:ADDR", "tls:ADDR" or "tls+unix:PATH"
// into the network of net.Listen and net.Dial, the address, and whether
// the connection is in TLS.
func splitAddr(s string) (network, addr string, useTLS bool, err error) {
	scheme, addr, ok := strings.Cut(s, ":")
	switch scheme {
	case "unix", "tcp":
		network = scheme
	case "tls":
		network, useTLS = "tcp", true
	case "tls+unix":
		network, useTLS = "unix", true
	default:
		ok = false
	}
	if !ok || addr == "" {
		return "", "", false, fmt.Errorf("bad address %q: want unix:PATH, tcp:HOST:PORT, tls:HOST:PORT or tls+unix:PATH", s)
	}
	return network, addr, useTLS, nil
}

// tlsHandshakeTimeout bounds the TLS handshake of an agent with the hub.
const tlsHandshakeTimeout = 10 * time.Second

// hostOf is the host of HOST:PORT, or addr.
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// setLog sends the log of the hub to stderr, stdout, or the end of a file.
func setLog(to string) error {
	switch to {
	case "", "stderr":
		log.SetOutput(os.Stderr)
	case "stdout":
		log.SetOutput(os.Stdout)
	default:
		f, err := os.OpenFile(to, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("--log: %w", err)
		}
		log.SetOutput(f) // open until the hub exits
	}
	return nil
}

// Handoff timeouts: see "Hub handoff" in design/SPEC.md.
const (
	handoffAnswer = 2 * time.Second  // a hub that does not answer is stale
	handoffDone   = 30 * time.Second // the old hub drains
	handoffDrain  = 10 * time.Second // HTTP requests in progress
	staleGrace    = 2 * time.Second  // between SIGTERM and SIGKILL of a stale hub
	portRelease   = 5 * time.Second  // a killed hub's TCP port becomes free
	// lockWait is the longest wait for the startup lock: more than the
	// longest takeover (handoffDone, or a forced takeover).
	lockWait = 45 * time.Second
)

// HandoffReady is how long a hub that handed over waits for the new hub's
// ready message, before it takes the listeners back.
var HandoffReady = 15 * time.Second

// hubRun is a hub command: its options, and the hub.
type hubRun struct {
	httpAddr, httpsAddr       string
	control                   string
	agentAddrs, launches, vks []string
	started                   []string // the agents of the command line, by name
	token                     string
	probation                 time.Duration
	info                      hubInfo          // for the hub file; the URL comes with the listener
	cert                      *tls.Certificate // of the TLS listeners, or nil
	h                         *hub.Hub
}

func runHub(ctx context.Context, args []string) error {
	_, _ = build.Hash() // of the file that runs, before a new build replaces it
	self, _ := os.Executable()
	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	r := &hubRun{}
	fs.StringVar(&r.httpAddr, "http", "127.0.0.1:8765", "GUI and API listen address ('' for none)")
	fs.StringVar(&r.httpsAddr, "https", "", "GUI and API listen address over HTTPS (default: none)")
	tlsCert := fs.String("tls-cert", "", "certificate of the HTTPS and TLS listeners, with --tls-key (default: a self-signed one, generated in $XDG_CONFIG_HOME/claude-hub)")
	tlsKey := fs.String("tls-key", "", "key of --tls-cert")
	logTo := fs.String("log", "stderr", "where the hub logs: a file (appended), stdout or stderr")
	fs.StringVar(&r.control, "control", defaultControlPath(), "control socket, for the handoff to a new hub ('' to turn it off)")
	var agentAddrs, launches, vks multiFlag
	fs.Var(&vks, "vk", "VM: start an agent inside this vk microVM (repeatable)")
	fs.Var(&agentAddrs, "agents", "agent listener, unix:PATH, tcp:ADDR, tls:ADDR or tls+unix:PATH (repeatable)")
	fs.Var(&launches, "launch", "NAME=COMMAND: start an agent that speaks on its stdio (repeatable)")
	orphan := fs.String("orphan-timeout", "", "the --orphan-timeout of the agents started in vk microVMs (default: the agent's)")
	selfUpgrade := fs.Bool("allow-self-upgrade", false, "let the hub replace itself on request (claude-hub upgrade [--revert], the GUI's Restart on new build and Revert); without it, it refuses")
	vkSelfUpgrade := fs.Bool("vk-allow-self-upgrade", false, "start the agents in vk microVMs with --allow-self-upgrade")
	upgradeFrom := fs.String("upgrade-from", self, "the binary that `claude-hub upgrade` starts in place of this hub")
	previous := fs.String("previous", defaultPreviousPath(), "where an upgrade keeps the running binary, for `claude-hub upgrade --revert` ('' for no revert)")
	fs.DurationVar(&r.probation, "probation", time.Minute, "after a handoff, how long this hub watches the new hub, to take the service back if it ends")
	check := fs.Bool("check", false, "check the options, print ok and exit")
	cf := addConfigFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := cf.load()
	if err != nil {
		return err
	}
	if err := cfg.apply(fs, "hub", cfg.Hub, "token"); err != nil {
		return err
	}
	if *orphan != "" {
		if _, err := time.ParseDuration(*orphan); err != nil {
			return fmt.Errorf("bad --orphan-timeout: %v", err)
		}
	}
	r.agentAddrs, r.launches, r.vks = agentAddrs, launches, vks
	r.started = append([]string{}, vks...)
	for _, l := range launches {
		name, command, ok := strings.Cut(l, "=")
		if !ok || name == "" || strings.TrimSpace(command) == "" {
			return fmt.Errorf("bad --launch %q: want NAME=COMMAND", l)
		}
		r.started = append(r.started, name)
	}
	needTLS := r.httpsAddr != ""
	var certHosts []string // the hosts of the TLS listeners, for a generated certificate
	if needTLS {
		certHosts = append(certHosts, hostOf(r.httpsAddr))
	}
	for _, a := range agentAddrs {
		network, addr, useTLS, err := splitAddr(a)
		if err != nil {
			return err
		}
		if useTLS {
			needTLS = true
			if network == "tcp" {
				certHosts = append(certHosts, hostOf(addr))
			}
		}
	}
	if r.httpAddr == "" && r.httpsAddr == "" {
		return errors.New("no GUI listener: give --http or --https")
	}
	if (*tlsCert != "" || *tlsKey != "") && !needTLS {
		return errors.New("--tls-cert and --tls-key are for --https and the tls: and tls+unix: agent listeners")
	}
	if *check {
		if *tlsCert != "" || *tlsKey != "" {
			if _, _, err := hubCert(*tlsCert, *tlsKey, nil); err != nil {
				return err
			}
		}
		fmt.Println("ok")
		return nil
	}
	if err := setLog(*logTo); err != nil {
		return err
	}
	if needTLS {
		cert, file, err := hubCert(*tlsCert, *tlsKey, certHosts)
		if err != nil {
			return err
		}
		r.cert, r.info.Cert = &cert, file
		log.Printf("TLS: certificate %s (SHA-256 %s)", file, fingerprint(cert.Leaf))
	}
	if r.token, err = cfg.hubToken(); err != nil {
		return err
	}
	if r.token == "" {
		r.token = readHubFile().Token
	}
	if r.token == "" {
		r.token = hub.NewToken()
	}
	hash, _ := build.Hash()
	r.info = hubInfo{Token: r.token, PID: os.Getpid(), Build: hash, Binary: self, Args: args, Cert: r.info.Cert}

	// Take over from a running hub, before listening. The startup lock
	// is held until the control socket accepts, so that two hubs that start
	// together do not both find no hub.
	ls := listeners{inherited: map[string]net.Listener{}}
	unlock := func() {}
	defer func() { unlock() }()
	lock := func() error {
		if r.control == "" {
			return nil
		}
		u, err := handoff.Lock(r.control+".lock", lockWait)
		if err != nil {
			return err
		}
		var once sync.Once
		unlock = func() { once.Do(u) }
		return nil
	}
	if err := lock(); err != nil {
		return err
	}
	var pred *handoff.Takeover // the hub that this one took over from: it watches us
	if r.control != "" {
		var err error
		if pred, err = ls.takeOver(r.control, r.token); err != nil {
			return err
		}
	}
	if pred != nil {
		defer pred.Release() // an end in order: the old hub must not come back
	}

	r.h = hub.New(hub.Config{Token: r.token, Context: ctx, LaunchedFile: launchedFilePath(), OrphanTimeout: *orphan,
		AllowSelfUpgrade: *selfUpgrade, VKAllowSelfUpgrade: *vkSelfUpgrade, UpgradeFrom: *upgradeFrom, PreviousFile: *previous, Args: args})
	for first := true; ; first = false {
		back, err := r.serve(ctx, &ls, pred, first, func() { unlock() })
		ls.closeInherited()
		if back == nil {
			return err
		}
		// The hub that took over failed: serve again, on the same sockets.
		if err := lock(); err != nil {
			for _, ln := range back {
				_ = ln.Close()
			}
			return err
		}
		ls = listeners{inherited: back}
	}
}

// serve serves the hub on the listeners of ls, until the hub ends or hands
// over. pred, if not nil, is the hub that this one took over from. It
// returns the listeners when the hub handed over and then took them back:
// the caller serves again.
func (r *hubRun) serve(ctx context.Context, ls *listeners, pred *handoff.Takeover, first bool, unlock func()) (back map[string]net.Listener, err error) {
	h := r.h
	own := map[string]net.Listener{} // the listeners to hand over, by name
	defer func() {
		for _, ln := range own {
			_ = ln.Close()
		}
	}()
	for _, a := range r.agentAddrs {
		network, addr, useTLS, err := splitAddr(a)
		if err != nil {
			return nil, err
		}
		ln, err := ls.listen("agents:"+a, network, addr)
		if err != nil {
			return nil, err
		}
		own["agents:"+a] = ln // the socket itself: a handoff passes it on
		log.Printf("agents: listening on %s", a)
		if useTLS {
			ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{*r.cert}, MinVersion: tls.VersionTLS13})
		}
		go func() { _ = h.ServeAgents(ln) }()
	}
	// The GUI listeners: plain HTTP, HTTPS, or both.
	type guiListener struct {
		ln     net.Listener
		scheme string
	}
	var gui []guiListener
	for _, g := range []struct{ scheme, addr string }{{"http", r.httpAddr}, {"https", r.httpsAddr}} {
		if g.addr == "" {
			continue
		}
		ln, err := ls.listen(g.scheme+":"+g.addr, "tcp", g.addr)
		if err != nil {
			return nil, err
		}
		own[g.scheme+":"+g.addr] = ln
		gui = append(gui, guiListener{ln, g.scheme})
	}
	var ctl *net.UnixListener
	if r.control != "" {
		l, err := ls.listen(handoff.Control, "unix", r.control)
		if err != nil {
			return nil, err
		}
		ctl = l.(*net.UnixListener)
		defer ctl.Close()
	}
	ls.closeInherited() // the ones that this hub does not use

	var started []string
	if first {
		started = r.started
		for _, l := range r.launches {
			name, command, _ := strings.Cut(l, "=")
			go func() {
				if err := h.Launch(ctx, name, strings.Fields(command)); err != nil && ctx.Err() == nil {
					log.Printf("launched agent %q: %v", name, err)
				}
			}()
		}
		for _, vm := range r.vks {
			go func() {
				if _, err := h.AddVK(hub.VKOptions{VM: vm}); err != nil && ctx.Err() == nil {
					log.Printf("--vk %s: %v", vm, err)
				}
			}()
		}
	}
	h.RestoreLaunched(ctx, started)

	// The event streams follow streams, not the request: a drain ends them.
	streams, endStreams := context.WithCancel(ctx)
	defer endStreams()
	srv := &http.Server{Handler: h.Handler(), BaseContext: func(net.Listener) context.Context { return streams }}
	if r.cert != nil {
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{*r.cert}, MinVersion: tls.VersionTLS12}
	}
	defer context.AfterFunc(ctx, func() { _ = srv.Close() })()

	type handed struct {
		succ *handoff.Successor
		err  error
	}
	var handingOver atomic.Bool
	handedOver := make(chan handed, 1)
	if ctl != nil {
		go func() {
			succ, err := handoff.Serve(ctl, r.token, func() (map[string]*os.File, error) {
				log.Printf("handoff: a new hub takes over: handing over the listeners")
				handingOver.Store(true)
				h.TakeoverBegins()
				if pred != nil {
					pred.Release() // this hub is no longer the one to watch
				}
				files := map[string]*os.File{}
				var errs []error
				for name, l := range own {
					f, err := handoff.Release(l)
					if err != nil {
						errs = append(errs, fmt.Errorf("%s: %w", name, err))
						continue
					}
					files[name] = f
				}
				return files, errors.Join(errs...)
			}, func() {
				endStreams()
				dctx, cancel := context.WithTimeout(ctx, handoffDrain)
				defer cancel()
				_ = srv.Shutdown(dctx)
				h.Close() // the agents connect again, to the new hub
			})
			handedOver <- handed{succ, err}
		}()
	}
	unlock() // the control socket accepts: the next hub can take over

	// The commands of the host use the first GUI listener: plain HTTP when
	// there is one, which needs no certificate.
	info := r.info
	info.URL = gui[0].scheme + "://" + guiHost(gui[0].ln.Addr())
	if gui[0].scheme == "http" {
		info.Cert = ""
	}
	removeHubFile := writeHubFile(info)
	for _, g := range gui {
		line := fmt.Sprintf("claude-hub: GUI at %s://%s/?token=%s", g.scheme, guiHost(g.ln.Addr()), r.token)
		fmt.Fprintln(os.Stderr, line) // scripts wait for it, whatever --log is
		if log.Writer() != os.Stderr {
			log.Print(line)
		}
	}
	if pred != nil {
		if err := pred.Ready(); err != nil {
			log.Printf("handoff: ready not sent to the old hub: %v", err)
		}
	}
	served := make(chan error, len(gui))
	for _, g := range gui {
		go func() {
			if g.scheme == "https" {
				served <- srv.ServeTLS(g.ln, "", "")
			} else {
				served <- srv.Serve(g.ln)
			}
		}()
	}
	// A shutdown or a handoff ends all of them; another error ends the hub.
	err = <-served
	if handingOver.Load() {
		// The new hub owns the listeners and rewrites the hub file.
		res := <-handedOver
		if res.succ == nil {
			return nil, fmt.Errorf("handoff: %w", res.err)
		}
		// A signal ends the watch: this hub exits.
		defer context.AfterFunc(ctx, res.succ.Close)()
		werr := res.succ.Watch(HandoffReady, r.probation)
		if werr == nil || ctx.Err() != nil {
			res.succ.Close()
			log.Printf("handoff: done")
			return nil, nil
		}
		log.Printf("handoff: %v: this hub takes the listeners back", werr)
		back, err := res.succ.TakeBack(staleGrace)
		if err != nil {
			return nil, fmt.Errorf("handoff: take the listeners back: %w", err)
		}
		h.TakeoverEnded()
		return back, nil
	}
	removeHubFile()
	if !errors.Is(err, http.ErrServerClosed) {
		return nil, err
	}
	return nil, nil
}

// listeners creates the hub's listeners, from the ones inherited from the
// previous hub when there are.
type listeners struct {
	inherited map[string]net.Listener // by name, until used
	forced    bool                    // a stale hub was killed: its TCP ports become free
}

// takeOver takes the listeners of the hub on the control socket, after it
// drained, or kills it if it does not answer. It returns the takeover when
// a hub handed over: that hub watches the connection.
func (ls *listeners) takeOver(control, token string) (*handoff.Takeover, error) {
	t, err := handoff.Request(control, token, handoffAnswer)
	var stale *handoff.StaleError
	switch {
	case err == nil:
		log.Printf("handoff: taking over from the running hub")
		if err := t.Wait(handoffDone); err != nil {
			log.Printf("handoff: %v; serving anyway", err)
		}
		ls.inherited = t.Listeners
		return t, nil
	case errors.Is(err, handoff.ErrNoHub):
	case errors.As(err, &stale):
		log.Printf("handoff: %v on %s: forced takeover", stale, control)
		stale.Kill(staleGrace)
		ls.forced = true
	case errors.Is(err, handoff.ErrRefused):
		return nil, fmt.Errorf("a hub runs on %s and %v (set CLAUDE_HUB_TOKEN, or the token of the configuration file, to its token)", control, err)
	default:
		return nil, fmt.Errorf("take over the running hub: %w", err)
	}
	return nil, nil
}

// listen returns the inherited listener name, or a new one.
func (ls *listeners) listen(name, network, addr string) (net.Listener, error) {
	if ln := ls.inherited[name]; ln != nil {
		delete(ls.inherited, name)
		log.Printf("handoff: inherited %s", name)
		return ln, nil
	}
	if network == "unix" {
		_ = os.Remove(addr)
	}
	ln, err := net.Listen(network, addr)
	for deadline := time.Now().Add(portRelease); err != nil && ls.forced && network == "tcp" &&
		errors.Is(err, syscall.EADDRINUSE) && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		ln, err = net.Listen(network, addr)
	}
	if err != nil {
		return nil, err
	}
	if network == "unix" {
		_ = os.Chmod(addr, 0o600)
	}
	return ln, nil
}

func (ls *listeners) closeInherited() {
	for name, ln := range ls.inherited {
		_ = ln.Close()
		delete(ls.inherited, name)
	}
}

// defaultControlPath is the control socket, or "" without XDG_RUNTIME_DIR.
func defaultControlPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "claude-hub.ctl")
}

// launchedFilePath is the launched-agents file, or "" without XDG_RUNTIME_DIR.
func launchedFilePath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "claude-hub.launched.json")
}

// readHubFile returns the content of the hub file, or zero.
func readHubFile() hubInfo {
	var info hubInfo
	if data, err := os.ReadFile(hubFilePath()); err == nil {
		_ = json.Unmarshal(data, &info)
	}
	return info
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
	hubAddr := fs.String("hub", "", "hub address: unix:PATH, tcp:HOST:PORT, tls:HOST:PORT, tls+unix:PATH or stdio")
	hubCertFile := fs.String("hub-cert", "", "with tls: and tls+unix:, the hub's certificate, or the CA that signed it (default: $XDG_CONFIG_HOME/claude-hub/hub.crt if it exists, and the system's CAs)")
	name := fs.String("name", "", "agent name (default: host name)")
	claude := fs.String("claude", "claude", "command that runs claude, split on spaces (may be a sandbox wrapper)")
	pluginDir := fs.String("plugin-dir", "", "where to write the plugin that claude loads (default: a temporary directory)")
	orphan := fs.Duration("orphan-timeout", 0, "exit after this long with no hub connection; 0: never (default: 30m with --hub stdio, else never)")
	stateDir := fs.String("state-dir", "", "directory of the session logs, of the binaries of an upgrade and, with --hub stdio, of the daemon's socket (default: claude-hub in the user cache directory)")
	daemon := fs.Bool("daemon", false, "internal: be the daemon of --hub stdio")
	selfUpgrade := fs.Bool("allow-self-upgrade", false, "let the hub replace this agent's binary in place (claude-hub upgrade --agent); without it, the agent refuses")
	cf := addConfigFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	file, err := cf.load()
	if err != nil {
		return err
	}
	cfg := agent.Config{Name: *name, Token: file.token(), Claude: strings.Fields(*claude),
		PluginDir: *pluginDir, OrphanTimeout: *orphan, AllowSelfUpgrade: *selfUpgrade}
	if cfg.Name == "" {
		cfg.Name, _ = os.Hostname()
	}
	dir := *stateDir
	if dir == "" {
		if cache, err := os.UserCacheDir(); err == nil {
			dir = filepath.Join(cache, "claude-hub")
		}
	}
	if dir != "" && !strings.ContainsAny(cfg.Name, "/\x00") {
		cfg.LogDir = filepath.Join(dir, "logs", cfg.Name)
	}
	if dir != "" {
		cfg.BinDir = filepath.Join(dir, "bin")
	}
	// After an upgrade in place, this process continues the sessions of
	// the previous image. Claude must not get the variable.
	stateFile := os.Getenv(agent.StateEnv)
	_ = os.Unsetenv(agent.StateEnv)
	newAgent := func() (*agent.Agent, net.Listener, error) {
		if stateFile != "" {
			return agent.Restore(cfg, stateFile)
		}
		return agent.New(cfg), nil, nil
	}
	if *hubAddr == "stdio" {
		orphanSet := false
		fs.Visit(func(f *flag.Flag) { orphanSet = orphanSet || f.Name == "orphan-timeout" })
		if !orphanSet {
			cfg.OrphanTimeout = defaultOrphanTimeout
		}
		d, err := newDetached(dir, cfg.Name)
		if err != nil {
			return err
		}
		if !*daemon {
			return d.attach(ctx, args)
		}
		a, ln, err := newAgent()
		if err != nil {
			return err
		}
		if ln == nil { // else: the socket of the previous image
			if ln, err = d.listen(); err != nil {
				return err
			}
		}
		defer ln.Close()
		log.Printf("agent daemon %q (pid %d): listening on %s", cfg.Name, os.Getpid(), ln.Addr())
		return a.Listen(ctx, ln)
	}
	network, addr, useTLS, err := splitAddr(*hubAddr)
	if err != nil {
		return err
	}
	serverName := ""
	if network == "tcp" {
		serverName = hostOf(addr)
	}
	if useTLS { // the trust is read again at each connection: a hub can get a new certificate
		if _, err := clientTLS(serverName, trustedCertFile(*hubCertFile)); err != nil {
			return err
		}
	}
	a, _, err := newAgent()
	if err != nil {
		return err
	}
	return a.Run(ctx, func() (*wire.Conn, error) {
		c, err := net.Dial(network, addr)
		if err != nil {
			return nil, err
		}
		if useTLS {
			conf, err := clientTLS(serverName, trustedCertFile(*hubCertFile))
			if err != nil {
				c.Close()
				return nil, err
			}
			tc := tls.Client(c, conf)
			_ = tc.SetDeadline(time.Now().Add(tlsHandshakeTimeout))
			if err := tc.Handshake(); err != nil {
				c.Close()
				return nil, fmt.Errorf("TLS with the hub: %w", err)
			}
			_ = tc.SetDeadline(time.Time{})
			c = tc
		}
		return wire.NewConn(c, c, c), nil
	})
}

// hubInfo is how a command on the host finds the running hub.
type hubInfo struct {
	URL    string   `json:"url"`
	Token  string   `json:"token"`
	PID    int      `json:"pid,omitempty"`
	Build  string   `json:"build,omitempty"`  // hash of the hub's binary
	Binary string   `json:"binary,omitempty"` // its path
	Args   []string `json:"args,omitempty"`   // the options of the hub command
	Cert   string   `json:"cert,omitempty"`   // with an https URL: the hub's certificate file
}

// defaultPreviousPath is the default of --previous: in the user cache
// directory, which outlives a reboot, or "" (no revert) without one.
func defaultPreviousPath() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cache, "claude-hub", "hub-previous")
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
	hubURL := fs.String("hub", "", "hub URL, with the token of CLAUDE_HUB_TOKEN or of the configuration file (default: the hub in $XDG_RUNTIME_DIR/claude-hub.json)")
	var o hub.VKOptions
	fs.StringVar(&o.Name, "name", "", "agent name (default: the VM)")
	fs.StringVar(&o.User, "user", "", "guest user that runs the agent (default: the one of `vk exec`)")
	fs.StringVar(&o.Claude, "claude", "", "command that runs claude in the VM (default: claude)")
	fs.StringVar(&o.OrphanTimeout, "orphan-timeout", "", "the agent exits after this long with no hub (default: the hub's, else 30m)")
	fs.BoolVar(&o.AllowSelfUpgrade, "allow-self-upgrade", false, "the agent's --allow-self-upgrade (default: the hub's --vk-allow-self-upgrade)")
	stop := fs.Bool("stop", false, "end the agent of the VM, and its sessions")
	cf := addConfigFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := cf.load()
	if err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("vk: want exactly one VM, after the options")
	}
	o.VM = fs.Arg(0)
	info, err := findHub(*hubURL, cfg.token())
	if err != nil {
		return err
	}
	if *stop {
		name := o.Name
		if name == "" {
			name = o.VM
		}
		if _, err := info.call(ctx, "DELETE", "/api/agents/"+url.PathEscape(name), nil); err != nil {
			return err
		}
		fmt.Printf("agent %q stopped\n", name)
		return nil
	}
	// The hub copies the binary into the VM and waits for the agent.
	answer, err := info.call(ctx, "POST", "/api/vk", o)
	if err != nil {
		return err
	}
	var res struct {
		Agent string `json:"agent"`
	}
	_ = json.Unmarshal(answer, &res)
	fmt.Printf("agent %q connected\n", res.Agent)
	return nil
}

// findHub returns the hub at url with token (CLAUDE_HUB_TOKEN, or the one
// of the configuration file), or, with no url, the hub of the hub file.
func findHub(url, token string) (hubInfo, error) {
	info := hubInfo{URL: url, Token: token}
	if info.URL == "" {
		data, err := os.ReadFile(hubFilePath())
		if err != nil {
			return info, fmt.Errorf("no running hub found (%v): start one, or use --hub URL and a token", err)
		}
		if err := json.Unmarshal(data, &info); err != nil {
			return info, fmt.Errorf("%s: %w", hubFilePath(), err)
		}
	}
	return info, nil
}

// call sends an API request to the hub and returns the body of the answer.
func (info hubInfo) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	var r io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(info.URL, "/")+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	client := &http.Client{Timeout: 5 * time.Minute}
	if req.URL.Scheme == "https" {
		conf, err := clientTLS(req.URL.Hostname(), trustedCertFile(info.Cert))
		if err != nil {
			return nil, err
		}
		client.Transport = &http.Transport{TLSClientConfig: conf}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("hub: %s", strings.TrimSpace(string(answer)))
	}
	return answer, nil
}

// upgradeWait is how long `claude-hub upgrade` waits for the new hub to serve.
const upgradeWait = 60 * time.Second

// runUpgrade asks the running hub to hand over to the build of its
// --upgrade-from (with --revert: its previous build), and waits until the
// hub at the same URL runs that build.
func runUpgrade(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	hubURL := fs.String("hub", "", "hub URL, with the token of CLAUDE_HUB_TOKEN or of the configuration file (default: the hub in $XDG_RUNTIME_DIR/claude-hub.json)")
	agentName := fs.String("agent", "", "upgrade this agent in place, not the hub")
	revert := fs.Bool("revert", false, "start the hub's previous build (the one before its last upgrade), not its --upgrade-from")
	cf := addConfigFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := cf.load()
	if err != nil {
		return err
	}
	if *revert && *agentName != "" {
		return errors.New("upgrade: --revert is for the hub, not with --agent")
	}
	if fs.NArg() != 0 {
		return errors.New("upgrade: unexpected argument (the hub's --upgrade-from names the binary)")
	}
	info, err := findHub(*hubURL, cfg.token())
	if err != nil {
		return err
	}
	if *agentName != "" {
		answer, err := info.call(ctx, "POST", "/api/agents/"+url.PathEscape(*agentName)+"/upgrade", nil)
		if err != nil {
			return err
		}
		var got struct {
			Build string `json:"build"`
		}
		_ = json.Unmarshal(answer, &got)
		fmt.Printf("agent %q runs build %s\n", *agentName, got.Build)
		return nil
	}
	endpoint := "/api/upgrade"
	if *revert {
		endpoint = "/api/revert"
	}
	answer, err := info.call(ctx, "POST", endpoint, nil)
	if err != nil {
		return err
	}
	var want struct {
		Build string `json:"build"`
	}
	_ = json.Unmarshal(answer, &want)
	for deadline := time.Now().Add(upgradeWait); ; {
		var v hub.VersionInfo
		if answer, err := info.call(ctx, "GET", "/api/version", nil); err == nil &&
			json.Unmarshal(answer, &v) == nil && v.Build == want.Build {
			fmt.Printf("the hub runs build %s\n", v.Build)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the hub at %s does not run build %s after %s", info.URL, want.Build, upgradeWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
