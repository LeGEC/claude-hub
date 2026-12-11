// Package hub keeps the agents and sessions, and serves the HTTP API and the GUI.
package hub

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"claude-hub/internal/wire"
)

// Config configures a hub.
type Config struct {
	Token string // required from agents (except launched ones) and from HTTP clients
	// Context ends the agents that the hub starts on an API request (AddVK).
	// Default: never.
	Context context.Context
	// LaunchedFile is the launched-agents file. Empty: the hub keeps none.
	LaunchedFile string
	// OrphanTimeout is the --orphan-timeout of the agents that the hub
	// starts in vk microVMs, unless the request gives one. Empty: the
	// agent's default.
	OrphanTimeout string
	// VKAllowSelfUpgrade starts the agents in vk microVMs with
	// --allow-self-upgrade, also when the request does not ask for it.
	VKAllowSelfUpgrade bool
	// AllowSelfUpgrade lets the hub hand over to another build on request
	// (Upgrade, Revert). A hub that a user starts takes over anyway.
	AllowSelfUpgrade bool
	// UpgradeFrom is the binary of the next build, and Args the options of
	// the hub command: an upgrade runs "UpgradeFrom hub Args".
	UpgradeFrom string
	Args        []string
	// PreviousFile is where an upgrade keeps a copy of the running binary,
	// for a revert. Empty: no revert.
	PreviousFile string
}

// Hub is the orchestrator state. All state is in memory.
type Hub struct {
	cfg      Config
	mu       sync.Mutex
	agents   map[string]*agentConn
	sessions map[string]*session
	order    []string   // session ids in creation order
	fileMu   sync.Mutex // guards the launched-agents file

	upMu      sync.Mutex // guards upFile, prevFile and takeover
	upFile    fileHash   // the file of --upgrade-from
	prevFile  fileHash   // the previous build, of a revert
	upgrading atomic.Bool
	takeover  chan struct{} // closed when a new hub takes over; guarded by upMu
}

type agentConn struct {
	name, host string
	claude     string // the agent's default command that runs claude
	version    int    // protocol version, from hello
	build      string // hash of the agent's binary, if it sent one
	launched   bool   // the hub started it
	conn       *wire.Conn
	errs       chan string // the agent's answers to an upgrade that it refused
	os, arch   string      // the platform of the agent, from hello
	asked      atomic.Bool // the hub asked it to upgrade
	upgradable bool        // the agent accepts upgrade, from hello
	sending    atomic.Bool // the hub sends it a binary

	// lists: list request -> where its answer goes. Guarded by Hub.mu.
	lists map[string]chan wire.Frame
}

// Entry is one item of a session log. The agent numbers the entries.
type Entry struct {
	Seq  int             `json:"seq"`
	Src  string          `json:"src"` // wire.SrcClaude, wire.SrcInput or wire.SrcAgent
	Data json.RawMessage `json:"data"`
	Time int64           `json:"time,omitempty"` // when the agent logged it, Unix milliseconds; absent from older agents
}

// session is the hub's copy of an agent's session. Everything but the log
// is derived from the log (see apply).
type session struct {
	id, agent, cwd  string
	claude          string // the command that runs claude, if not the agent's default
	resume          string // the Claude session id that it was started with, if any
	resumes         string // the session that it continues (see ResumeSession), if any
	resumeError     string // Claude's answer when it could not resume the conversation
	log             []Entry
	changed         chan struct{} // closed and replaced on each append
	claudeSessionID string
	title           string             // the session name (/rename), if any
	model           string             // the model of the last main-thread reply, or of init, or the one asked at start
	permissionMode  string             // the mode of init or of the last change, or the one asked at start
	controls        map[string]string  // hub control request_id -> its subtype, until Claude answers
	pending         map[string]request // can_use_tool request_id -> the request
	working         bool               // a user message has no result yet
	exited          bool
}

// request is a pending can_use_tool request.
type request struct {
	tool  string
	input json.RawMessage
}

// askTool is the tool that Claude uses to ask the user a question. Its
// can_use_tool request is the question; the answers go back in the input.
const askTool = "AskUserQuestion"

// newSession returns the session of a start frame. Claude sends its init
// only after the first user message: until then, the model and the
// permission mode are the ones asked at start (empty: Claude's defaults).
func newSession(id, agent string, start wire.Frame) *session {
	return &session{id: id, agent: agent, cwd: start.Cwd, claude: start.Claude,
		resume: start.Resume, resumes: start.Resumes, model: start.Model, permissionMode: start.PermissionMode,
		changed: make(chan struct{}), controls: map[string]string{}, pending: map[string]request{}}
}

// New returns an empty hub.
func New(cfg Config) *Hub {
	if cfg.Context == nil {
		cfg.Context = context.Background()
	}
	return &Hub{cfg: cfg, agents: map[string]*agentConn{}, sessions: map[string]*session{}, takeover: make(chan struct{})}
}

// NewToken returns a random token.
func NewToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (h *Hub) tokenOK(t string) bool {
	return subtle.ConstantTimeCompare([]byte(t), []byte(h.cfg.Token)) == 1
}

// ServeAgents accepts agent connections on ln until it is closed.
func (h *Hub) ServeAgents(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			if err := h.serveAgent(wire.NewConn(c, c, c), "", false, nil); err != nil {
				log.Printf("agent %s: %v", c.RemoteAddr(), err)
			}
		}()
	}
}

// Launch runs cmd as an agent that speaks the wire protocol on its stdin/stdout.
// The agent is registered as name, and recorded in the launched-agents
// file. It returns when the stream ends or ctx ends.
func (h *Hub) Launch(ctx context.Context, name string, cmd []string) error {
	return h.launchRecorded(ctx, Launched{Name: name, Command: cmd}, cmd, nil)
}

// errNameInUse means that an agent of that name is connected.
var errNameInUse = errors.New("agent name already in use")

// launchRecorded is launch, with the entry l in the launched-agents file.
// The entry is removed if the agent does not register, except when the
// name belongs to a connected agent: then the entry is that agent's.
func (h *Hub) launchRecorded(ctx context.Context, l Launched, cmd []string, ready func()) error {
	h.mu.Lock()
	_, used := h.agents[l.Name]
	h.mu.Unlock()
	if used {
		return fmt.Errorf("%w: %s", errNameInUse, l.Name)
	}
	h.remember(l)
	registered := false
	err := h.launch(ctx, l.Name, cmd, func() {
		registered = true
		if ready != nil {
			ready()
		}
	})
	if !registered && !errors.Is(err, errNameInUse) && ctx.Err() == nil {
		h.forget(l.Name)
	}
	return err
}

// launch is Launch; it calls ready (if not nil) when the agent is registered.
func (h *Hub) launch(ctx context.Context, name string, cmd []string, ready func()) error {
	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	c.Stderr = os.Stderr
	stdin, err := c.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	err = h.serveAgent(wire.NewConn(stdout, stdin, stdin), name, true, ready)
	_ = stdin.Close()
	if werr := c.Wait(); err == nil {
		err = werr
	}
	return err
}

// Close closes the agent connections, and forgets them at once: a request
// that comes next does not find a closed connection.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, a := range h.agents {
		_ = a.conn.Close()
		delete(h.agents, name)
	}
}

// serveAgent serves one agent connection. A launched agent (name given) is
// trusted without a token. ready, if not nil, is called when the agent is
// registered.
func (h *Hub) serveAgent(conn *wire.Conn, name string, launched bool, ready func()) error {
	defer conn.Close()
	hello, err := conn.Recv()
	if err != nil {
		return err
	}
	if hello.Type != wire.Hello {
		return fmt.Errorf("first frame %q, want hello", hello.Type)
	}
	if !launched && !h.tokenOK(hello.Token) {
		_ = conn.Send(wire.Frame{Type: wire.Error, Error: "bad token"})
		return errors.New("bad token")
	}
	if name == "" {
		name = hello.Agent
	}
	if name == "" {
		name = hello.Host
	}
	a := &agentConn{name: name, host: hello.Host, claude: hello.Claude, conn: conn,
		version: max(hello.Version, 1), build: hello.Build, launched: launched, errs: make(chan string, 1),
		os: hello.OS, arch: hello.Arch, upgradable: hello.Upgradable}
	if launched {
		h.mu.Lock()
		_, used := h.agents[name]
		h.mu.Unlock()
		if used {
			_ = conn.Send(wire.Frame{Type: wire.Error, Error: "agent name already in use: " + name})
			return fmt.Errorf("%w: %s", errNameInUse, name)
		}
	}
	// welcome goes first: once the agent is registered, an API call can
	// send it a frame, and the agent takes its first frame for the answer
	// to hello.
	if err := conn.Send(wire.Frame{Type: wire.Welcome}); err != nil {
		return err
	}
	h.mu.Lock()
	if old := h.agents[name]; old != nil {
		// The same agent connects again before its dead connection was
		// noticed. A refusal would make it exit and kill its sessions.
		_ = old.conn.Close()
	}
	h.agents[name] = a
	h.mu.Unlock()
	log.Printf("agent %q connected (host %q)", name, hello.Host)
	defer h.agentGone(a)

	if ready != nil {
		ready()
	}
	for {
		f, err := conn.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch f.Type {
		case wire.Session:
			h.mu.Lock()
			if s := h.sessions[f.Session]; s == nil {
				h.sessions[f.Session] = newSession(f.Session, name, f)
				h.order = append(h.order, f.Session)
			} else {
				s.agent = name
			}
			h.mu.Unlock()
		case wire.Event:
			h.mu.Lock()
			if s := h.sessions[f.Session]; s != nil && f.Seq == len(s.log)+1 { // else: already known
				s.apply(Entry{Seq: f.Seq, Src: f.Src, Data: f.Data, Time: f.Time})
			}
			h.mu.Unlock()
		case wire.Need:
			h.sendBinary(a, f.Build)
		case wire.Conversations:
			h.mu.Lock()
			ch := a.lists[f.Request]
			delete(a.lists, f.Request)
			h.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		case wire.Error:
			select {
			case a.errs <- f.Error:
			default:
			}
		}
	}
}

// agentGone forgets the connection. The sessions stay: the agent owns them,
// and can connect again.
func (h *Hub) agentGone(a *agentConn) {
	log.Printf("agent %q disconnected", a.name)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agents[a.name] == a { // else: replaced by a new connection of the same agent
		delete(h.agents, a.name)
	}
}

// apply adds an entry to the log, updates the derived state and wakes the
// subscribers. h.mu must be held.
func (s *session) apply(e Entry) {
	var ev struct {
		Type      string          `json:"type"`
		Subtype   string          `json:"subtype"`
		SessionID string          `json:"session_id"`
		RequestID string          `json:"request_id"`
		Title     string          `json:"title"`
		Model     string          `json:"model"`
		Mode      string          `json:"permissionMode"`
		IsError   bool            `json:"is_error"`
		Errors    []string        `json:"errors"`
		Parent    json.RawMessage `json:"parent_tool_use_id"`
		Message   struct {
			Model string `json:"model"`
		} `json:"message"`
		Request struct {
			Subtype  string          `json:"subtype"`
			ToolName string          `json:"tool_name"`
			Input    json.RawMessage `json:"input"`
		} `json:"request"`
		Response struct {
			Subtype   string `json:"subtype"`
			RequestID string `json:"request_id"`
			Response  struct {
				Model string `json:"model"`
				Mode  string `json:"mode"`
			} `json:"response"`
		} `json:"response"`
	}
	_ = json.Unmarshal(e.Data, &ev)
	switch e.Src {
	case wire.SrcClaude:
		switch {
		case ev.Type == "system" && ev.Subtype == "init":
			s.claudeSessionID = ev.SessionID
			s.model, s.permissionMode = ev.Model, ev.Mode
		case ev.Type == "system" && ev.Subtype == "status" && ev.Mode != "":
			s.permissionMode = ev.Mode
		case ev.Type == "system" && ev.Subtype == "session_title_changed":
			s.title = ev.Title
		case ev.Type == "control_response": // Claude's answer to a hub control request
			r := ev.Response
			if s.controls[r.RequestID] == "set_model" && r.Subtype == "success" && r.Response.Model != "" {
				s.model = r.Response.Model
			}
			if s.controls[r.RequestID] == "set_permission_mode" && r.Subtype == "success" && r.Response.Mode != "" {
				s.permissionMode = r.Response.Mode
			}
			delete(s.controls, r.RequestID)
		case ev.Type == "assistant":
			// /model emits no event: the model shows in the next reply. The
			// replies of subagents and the synthetic ones (local commands,
			// errors) do not count.
			main := len(ev.Parent) == 0 || string(ev.Parent) == "null"
			if main && ev.Message.Model != "" && ev.Message.Model != "<synthetic>" {
				s.model = ev.Message.Model
			}
		case ev.Type == "control_request" && ev.Request.Subtype == "can_use_tool":
			s.pending[ev.RequestID] = request{ev.Request.ToolName, ev.Request.Input}
		case ev.Type == "control_cancel_request":
			delete(s.pending, ev.RequestID)
		case ev.Type == "result":
			s.working = false
			// Claude refuses a --resume before init, with an error result:
			// it does not know the conversation.
			if ev.IsError && len(ev.Errors) > 0 && s.resume != "" && s.claudeSessionID == "" {
				s.resumeError = strings.Join(ev.Errors, "; ")
			}
		}
	case wire.SrcInput:
		switch ev.Type {
		case "user":
			s.working = true
		case "control_request":
			s.controls[ev.RequestID] = ev.Request.Subtype
		case "control_response":
			delete(s.pending, ev.Response.RequestID)
		}
	case wire.SrcAgent:
		s.exited, s.working = true, false
		s.pending = map[string]request{}
		s.controls = map[string]string{}
	}
	s.log = append(s.log, e)
	close(s.changed)
	s.changed = make(chan struct{})
}

// state is the derived state shown to the user. h.mu must be held.
func (h *Hub) state(s *session) string {
	switch {
	case s.exited:
		return "exited"
	case h.agents[s.agent] == nil:
		return "disconnected"
	case len(s.pending) > 0:
		for _, r := range s.pending {
			if r.tool == askTool {
				return "question"
			}
		}
		return "permission"
	case s.working:
		return "working"
	}
	return "idle"
}

// StartOptions are the parameters of a new session.
type StartOptions struct {
	Agent          string `json:"agent"`
	Cwd            string `json:"cwd"`
	Model          string `json:"model"`
	PermissionMode string `json:"permission_mode"`
	Resume         string `json:"resume"`
	Claude         string `json:"claude"` // command that runs claude, split on spaces; empty: the agent's default
	Resumes        string `json:"-"`      // the session that the new one continues: set by ResumeSession
}

var (
	errNotFound     = errors.New("not found")
	errInvalid      = errors.New("invalid request")
	errNotConnected = errors.New("the session has exited or its agent is not connected")
)

// StartSession asks an agent to start Claude and returns the new session id.
func (h *Hub) StartSession(o StartOptions) (string, error) {
	id := NewToken()[:12]
	h.mu.Lock()
	a := h.agents[o.Agent]
	if a == nil {
		h.mu.Unlock()
		return "", fmt.Errorf("agent %q: %w", o.Agent, errNotFound)
	}
	start := wire.Frame{Type: wire.Start, Session: id, Cwd: o.Cwd, Model: o.Model,
		PermissionMode: o.PermissionMode, Resume: o.Resume, Resumes: o.Resumes, Claude: o.Claude}
	h.sessions[id] = newSession(id, o.Agent, start)
	h.order = append(h.order, id)
	h.mu.Unlock()
	return id, a.conn.Send(start)
}

// liveAgent returns the connection to the agent of a session that can take input.
func (h *Hub) liveAgent(id string) (*wire.Conn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		return nil, errNotFound
	}
	a := h.agents[s.agent]
	if a == nil || s.exited {
		return nil, errNotConnected
	}
	return a.conn, nil
}

// sendInput sends one stream-json line for the session's Claude. It appears
// in the log when the agent has taken it.
func (h *Hub) sendInput(id string, v any) error {
	conn, err := h.liveAgent(id)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(v)
	return conn.Send(wire.Frame{Type: wire.Input, Session: id, Data: data})
}

// SendMessage sends a user message.
func (h *Hub) SendMessage(id, text string) error {
	return h.sendInput(id, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
}

// control sends a control request to the session's Claude.
func (h *Hub) control(id string, request map[string]any) error {
	return h.sendInput(id, map[string]any{"type": "control_request", "request_id": "hub-" + NewToken()[:8],
		"request": request})
}

// Interrupt stops the current turn; the session stays alive.
func (h *Hub) Interrupt(id string) error {
	return h.control(id, map[string]any{"subtype": "interrupt"})
}

// PermissionModes are the modes that Claude accepts.
var PermissionModes = []string{"default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions"}

// SetPermissionMode changes the permission mode of a running session. Claude
// answers in the log (a control_response, then a system/status).
func (h *Hub) SetPermissionMode(id, mode string) error {
	if !slices.Contains(PermissionModes, mode) {
		return fmt.Errorf("%w: permission mode %q: must be one of %s", errInvalid, mode, strings.Join(PermissionModes, ", "))
	}
	return h.control(id, map[string]any{"subtype": "set_permission_mode", "mode": mode})
}

// SetModel changes the model of a running session (an alias like "sonnet" or
// a full model name). Claude answers in the log with the full name.
func (h *Hub) SetModel(id, model string) error {
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("%w: empty model", errInvalid)
	}
	return h.control(id, map[string]any{"subtype": "set_model", "model": strings.TrimSpace(model)})
}

// AnswerPermission answers a pending can_use_tool request. With allow, the
// tool runs with updatedInput, or with the input of the request if
// updatedInput is empty. This is also how a question of Claude is answered:
// the updated input of AskUserQuestion carries the answers.
func (h *Hub) AnswerPermission(id, requestID string, allow bool, message string, updatedInput json.RawMessage) error {
	h.mu.Lock()
	var req request
	ok := false
	if s := h.sessions[id]; s != nil {
		// Removed now, not when the answer comes back in the log: a second
		// answer to the same request must fail.
		req, ok = s.pending[requestID]
		delete(s.pending, requestID)
	}
	h.mu.Unlock()
	if !ok {
		return fmt.Errorf("permission request %q: %w", requestID, errNotFound)
	}
	input := req.input
	if len(updatedInput) > 0 && string(updatedInput) != "null" {
		input = updatedInput
	}
	decision := map[string]any{"behavior": "allow", "updatedInput": input}
	if !allow {
		if message == "" {
			message = "Denied by the user."
		}
		decision = map[string]any{"behavior": "deny", "message": message}
	}
	return h.sendInput(id, map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": requestID, "response": decision}})
}

// StopSession kills the session's Claude process.
func (h *Hub) StopSession(id string) error {
	conn, err := h.liveAgent(id)
	if err != nil {
		return err
	}
	return conn.Send(wire.Frame{Type: wire.Stop, Session: id})
}

// AgentInfo describes a connected agent.
type AgentInfo struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Claude   string `json:"claude"` // default command that runs claude
	Sessions int    `json:"sessions"`
	Version  int    `json:"version"`  // protocol version
	Build    string `json:"build"`    // hash of the agent's binary
	Launched bool   `json:"launched"` // the hub started it
	OS       string `json:"os"`       // the platform of the agent, if it sent one
	Arch     string `json:"arch"`
	// Upgradable: the agent accepts an upgrade in place (--allow-self-upgrade).
	Upgradable bool `json:"upgradable"`
}

// Agents lists the connected agents, sorted by name.
func (h *Hub) Agents() []AgentInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []AgentInfo{}
	for _, a := range h.agents {
		n := 0
		for _, s := range h.sessions {
			if s.agent == a.name && !s.exited {
				n++
			}
		}
		out = append(out, AgentInfo{Name: a.name, Host: a.host, Claude: a.claude, Sessions: n,
			Version: a.version, Build: a.build, Launched: a.launched, OS: a.os, Arch: a.arch, Upgradable: a.upgradable})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SessionInfo describes a session.
type SessionInfo struct {
	ID              string `json:"id"`
	Agent           string `json:"agent"`
	Cwd             string `json:"cwd"`
	Claude          string `json:"claude"`
	State           string `json:"state"` // idle, working, permission, question, disconnected, exited
	ClaudeSessionID string `json:"claude_session_id"`
	Title           string `json:"title"` // the session name (/rename), if any
	Model           string `json:"model"` // the active model, as Claude reports it
	PermissionMode  string `json:"permission_mode"`
	Pending         int    `json:"pending"`
	Resumes         string `json:"resumes"` // the session that this one continues, if any
	Resume          string `json:"resume"`  // the Claude session id that it was started with, if any
	// ResumeError is Claude's answer when it could not resume that
	// conversation (it does not know it): the session then ended at once.
	ResumeError string `json:"resume_error"`
}

// Sessions lists the sessions in creation order.
func (h *Hub) Sessions() []SessionInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []SessionInfo{}
	for _, id := range h.order {
		s := h.sessions[id]
		out = append(out, SessionInfo{ID: s.id, Agent: s.agent, Cwd: s.cwd, Claude: s.claude, State: h.state(s),
			ClaudeSessionID: s.claudeSessionID, Title: s.title, Model: s.model, PermissionMode: s.permissionMode,
			Pending: len(s.pending), Resumes: s.resumes, Resume: s.resume, ResumeError: s.resumeError})
	}
	return out
}

// follow calls emit for every log entry from the start, then for new entries,
// until ctx ends or emit fails.
func (h *Hub) follow(ctx context.Context, id string, emit func(Entry) error) error {
	next := 0
	for {
		h.mu.Lock()
		s := h.sessions[id]
		if s == nil {
			h.mu.Unlock()
			return errNotFound
		}
		batch := append([]Entry(nil), s.log[next:]...)
		changed := s.changed
		h.mu.Unlock()
		for _, e := range batch {
			if err := emit(e); err != nil {
				return err
			}
		}
		next += len(batch)
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}
