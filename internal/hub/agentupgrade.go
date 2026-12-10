package hub

import (
	"errors"
	"fmt"
	"time"

	"claude-hub/internal/wire"
)

// agentUpgradeTimeout is how long the hub waits for an upgraded agent to
// connect again.
var agentUpgradeTimeout = 60 * time.Second

// UpgradeAgent tells the agent to execute a new binary in place, with its
// sessions, and waits until it is connected again. For an agent in a vk
// microVM, the binary is this hub's, which the hub installs in the VM; for
// the others, it is the file at the agent's own path. It returns the
// agent's new build. See "Agent upgrade" in design/SPEC.md.
func (h *Hub) UpgradeAgent(name string) (string, error) {
	h.mu.Lock()
	a := h.agents[name]
	h.mu.Unlock()
	if a == nil {
		return "", fmt.Errorf("agent %q: %w", name, errNotFound)
	}
	if err := a.needVersion(3); err != nil {
		return "", err
	}
	path := ""
	if a.launched {
		h.fileMu.Lock()
		list := h.launchedList()
		h.fileMu.Unlock()
		for _, l := range list {
			if l.Name == name && l.VK != nil {
				var err error
				if path, err = h.vkInstall(*l.VK); err != nil {
					return "", err
				}
			}
		}
	}
	select { // an answer to an earlier request
	case <-a.errs:
	default:
	}
	if err := a.conn.Send(wire.Frame{Type: wire.Upgrade, Path: path}); err != nil {
		return "", err
	}
	restarted := false
	for deadline := time.Now().Add(agentUpgradeTimeout); ; {
		select {
		case msg := <-a.errs:
			return "", fmt.Errorf("agent %q: %s", name, msg)
		case <-time.After(20 * time.Millisecond):
		}
		h.mu.Lock()
		cur := h.agents[name]
		h.mu.Unlock()
		switch {
		case cur != nil && cur != a:
			return cur.build, nil
		case cur == nil && a.launched && !restarted:
			// Its attach process ended with the connection.
			restarted = true
			h.RestoreLaunched(h.cfg.Context, nil)
		case time.Now().After(deadline):
			return "", fmt.Errorf("agent %q did not connect again after the upgrade", name)
		}
	}
}

// moveStopTimeout is how long MoveSession waits for the end of claude.
var moveStopTimeout = 10 * time.Second

// MoveSession stops the session and starts a new one on another agent,
// which resumes the Claude session with the same directory, model,
// permission mode and command. The agents must see the same files. It
// returns the new session id.
func (h *Hub) MoveSession(id, agent string) (string, error) {
	h.mu.Lock()
	s := h.sessions[id]
	if s == nil {
		h.mu.Unlock()
		return "", fmt.Errorf("session %q: %w", id, errNotFound)
	}
	if h.agents[agent] == nil {
		h.mu.Unlock()
		return "", fmt.Errorf("agent %q: %w", agent, errNotFound)
	}
	if s.claudeSessionID == "" {
		h.mu.Unlock()
		return "", conflictError("the session has no Claude session id yet: nothing to resume")
	}
	o := StartOptions{Agent: agent, Cwd: s.cwd, Model: s.model, PermissionMode: s.permissionMode,
		Resume: s.claudeSessionID, Claude: s.claude}
	exited := s.exited
	h.mu.Unlock()
	if !exited {
		if err := h.StopSession(id); err != nil {
			if errors.Is(err, errNotConnected) {
				return "", conflictError("the session's agent is not connected: its claude cannot be stopped")
			}
			return "", err
		}
		for deadline := time.Now().Add(moveStopTimeout); ; time.Sleep(10 * time.Millisecond) {
			h.mu.Lock()
			exited = s.exited
			h.mu.Unlock()
			if exited {
				break
			}
			if time.Now().After(deadline) {
				return "", fmt.Errorf("session %q: claude did not end", id)
			}
		}
	}
	return h.StartSession(o)
}
