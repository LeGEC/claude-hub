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
	"sort"
	"sync"

	"claude-hub/internal/wire"
)

// Config configures a hub.
type Config struct {
	Token string // required from agents (except launched ones) and from HTTP clients
}

// Hub is the orchestrator state. All state is in memory.
type Hub struct {
	cfg      Config
	mu       sync.Mutex
	agents   map[string]*agentConn
	sessions map[string]*session
	order    []string // session ids in creation order
}

type agentConn struct {
	name, host string
	conn       *wire.Conn
}

// Entry is one item of a session log.
type Entry struct {
	Seq  int             `json:"seq"`
	Src  string          `json:"src"` // "claude" or "hub"
	Data json.RawMessage `json:"data"`
}

type session struct {
	id, agent, cwd  string
	status          string // running, exited
	claudeSessionID string
	log             []Entry
	changed         chan struct{}              // closed and replaced on each append
	pending         map[string]json.RawMessage // can_use_tool request_id -> tool input
}

// New returns an empty hub.
func New(cfg Config) *Hub {
	return &Hub{cfg: cfg, agents: map[string]*agentConn{}, sessions: map[string]*session{}}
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
			if err := h.serveAgent(wire.NewConn(c, c, c), "", true); err != nil {
				log.Printf("agent %s: %v", c.RemoteAddr(), err)
			}
		}()
	}
}

// Launch runs cmd as an agent that speaks the wire protocol on its stdin/stdout.
// The agent is registered as name. It returns when the agent exits or ctx ends.
func (h *Hub) Launch(ctx context.Context, name string, cmd []string) error {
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
	err = h.serveAgent(wire.NewConn(stdout, stdin, stdin), name, false)
	_ = stdin.Close()
	if werr := c.Wait(); err == nil {
		err = werr
	}
	return err
}

func (h *Hub) serveAgent(conn *wire.Conn, name string, checkToken bool) error {
	defer conn.Close()
	hello, err := conn.Recv()
	if err != nil {
		return err
	}
	if hello.Type != wire.Hello {
		return fmt.Errorf("first frame %q, want hello", hello.Type)
	}
	if checkToken && !h.tokenOK(hello.Token) {
		_ = conn.Send(wire.Frame{Type: "error", Error: "bad token"})
		return errors.New("bad token")
	}
	if name == "" {
		name = hello.Agent
	}
	if name == "" {
		name = hello.Host
	}
	a := &agentConn{name: name, host: hello.Host, conn: conn}
	h.mu.Lock()
	if _, dup := h.agents[name]; dup {
		h.mu.Unlock()
		_ = conn.Send(wire.Frame{Type: "error", Error: "agent name already in use: " + name})
		return fmt.Errorf("duplicate agent name %q", name)
	}
	h.agents[name] = a
	h.mu.Unlock()
	log.Printf("agent %q connected (host %q)", name, hello.Host)
	defer h.agentGone(a)

	if err := conn.Send(wire.Frame{Type: wire.Welcome}); err != nil {
		return err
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
		case wire.Event:
			h.claudeEvent(f.Session, f.Data)
		case wire.Exit:
			h.sessionExit(f.Session, f.Code, f.Error)
		}
	}
}

func (h *Hub) agentGone(a *agentConn) {
	log.Printf("agent %q disconnected", a.name)
	h.mu.Lock()
	delete(h.agents, a.name)
	var orphans []string
	for id, s := range h.sessions {
		if s.agent == a.name && s.status != "exited" {
			orphans = append(orphans, id)
		}
	}
	h.mu.Unlock()
	for _, id := range orphans {
		h.sessionExit(id, -1, "agent disconnected")
	}
}

// appendLocked adds an entry to the log and wakes the subscribers. h.mu must be held.
func (s *session) appendLocked(src string, data json.RawMessage) {
	s.log = append(s.log, Entry{Seq: len(s.log) + 1, Src: src, Data: data})
	close(s.changed)
	s.changed = make(chan struct{})
}

func (h *Hub) claudeEvent(id string, data json.RawMessage) {
	var ev struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		SessionID string `json:"session_id"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string          `json:"subtype"`
			Input   json.RawMessage `json:"input"`
		} `json:"request"`
	}
	_ = json.Unmarshal(data, &ev)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		return
	}
	switch {
	case ev.Type == "system" && ev.Subtype == "init":
		s.claudeSessionID = ev.SessionID
	case ev.Type == "control_request" && ev.Request.Subtype == "can_use_tool":
		s.pending[ev.RequestID] = ev.Request.Input
	case ev.Type == "control_cancel_request":
		delete(s.pending, ev.RequestID)
	}
	s.appendLocked("claude", data)
}

func (h *Hub) sessionExit(id string, code int, errMsg string) {
	data, _ := json.Marshal(map[string]any{"type": "exit", "code": code, "error": errMsg})
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil || s.status == "exited" {
		return
	}
	s.status = "exited"
	s.pending = map[string]json.RawMessage{}
	s.appendLocked("hub", data)
}

// StartOptions are the parameters of a new session.
type StartOptions struct {
	Agent          string `json:"agent"`
	Cwd            string `json:"cwd"`
	Model          string `json:"model"`
	PermissionMode string `json:"permission_mode"`
	Resume         string `json:"resume"`
}

var errNotFound = errors.New("not found")

// StartSession asks an agent to start Claude and returns the new session id.
func (h *Hub) StartSession(o StartOptions) (string, error) {
	id := NewToken()[:12]
	h.mu.Lock()
	a := h.agents[o.Agent]
	if a == nil {
		h.mu.Unlock()
		return "", fmt.Errorf("agent %q: %w", o.Agent, errNotFound)
	}
	h.sessions[id] = &session{id: id, agent: o.Agent, cwd: o.Cwd, status: "running",
		changed: make(chan struct{}), pending: map[string]json.RawMessage{}}
	h.order = append(h.order, id)
	h.mu.Unlock()
	err := a.conn.Send(wire.Frame{Type: wire.Start, Session: id, Cwd: o.Cwd, Model: o.Model,
		PermissionMode: o.PermissionMode, Resume: o.Resume})
	if err != nil {
		h.sessionExit(id, -1, err.Error())
	}
	return id, nil
}

// sendInput writes one stream-json line to the session's Claude.
func (h *Hub) sendInput(id string, data json.RawMessage) error {
	h.mu.Lock()
	s := h.sessions[id]
	if s == nil || s.status == "exited" {
		h.mu.Unlock()
		return errNotFound
	}
	a := h.agents[s.agent]
	h.mu.Unlock()
	if a == nil {
		return errNotFound
	}
	return a.conn.Send(wire.Frame{Type: wire.Input, Session: id, Data: data})
}

// SendMessage sends a user message.
func (h *Hub) SendMessage(id, text string) error {
	data, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	return h.sendInput(id, data)
}

// AnswerPermission answers a pending can_use_tool request.
func (h *Hub) AnswerPermission(id, requestID string, allow bool, message string) error {
	h.mu.Lock()
	s := h.sessions[id]
	var input json.RawMessage
	ok := false
	if s != nil {
		input, ok = s.pending[requestID]
		delete(s.pending, requestID)
	}
	h.mu.Unlock()
	if !ok {
		return errNotFound
	}
	decision := map[string]any{"behavior": "allow", "updatedInput": input}
	if !allow {
		if message == "" {
			message = "Denied by the user."
		}
		decision = map[string]any{"behavior": "deny", "message": message}
	}
	data, _ := json.Marshal(map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": requestID, "response": decision}})
	if err := h.sendInput(id, data); err != nil {
		return err
	}
	note, _ := json.Marshal(map[string]any{"type": "permission_answer", "request_id": requestID, "allow": allow, "message": message})
	h.mu.Lock()
	s.appendLocked("hub", note)
	h.mu.Unlock()
	return nil
}

// StopSession kills the session's Claude process.
func (h *Hub) StopSession(id string) error {
	h.mu.Lock()
	s := h.sessions[id]
	if s == nil {
		h.mu.Unlock()
		return errNotFound
	}
	a := h.agents[s.agent]
	h.mu.Unlock()
	if a == nil || s.status == "exited" {
		h.sessionExit(id, -1, "stopped")
		return nil
	}
	return a.conn.Send(wire.Frame{Type: wire.Stop, Session: id})
}

// AgentInfo describes a connected agent.
type AgentInfo struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Sessions int    `json:"sessions"`
}

// Agents lists the connected agents, sorted by name.
func (h *Hub) Agents() []AgentInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []AgentInfo{}
	for _, a := range h.agents {
		n := 0
		for _, s := range h.sessions {
			if s.agent == a.name && s.status != "exited" {
				n++
			}
		}
		out = append(out, AgentInfo{Name: a.name, Host: a.host, Sessions: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SessionInfo describes a session.
type SessionInfo struct {
	ID              string `json:"id"`
	Agent           string `json:"agent"`
	Cwd             string `json:"cwd"`
	Status          string `json:"status"`
	ClaudeSessionID string `json:"claude_session_id"`
	Pending         int    `json:"pending"`
}

// Sessions lists the sessions in creation order.
func (h *Hub) Sessions() []SessionInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []SessionInfo{}
	for _, id := range h.order {
		s := h.sessions[id]
		out = append(out, SessionInfo{ID: s.id, Agent: s.agent, Cwd: s.cwd, Status: s.status,
			ClaudeSessionID: s.claudeSessionID, Pending: len(s.pending)})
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
