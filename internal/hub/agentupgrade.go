package hub

import (
	"errors"
	"fmt"
	"io"
	"log"
	"runtime"
	"time"

	"claude-hub/internal/build"
	"claude-hub/internal/wire"
)

// agentUpgradeTimeout is how long the hub waits for an upgraded agent to
// connect again.
var agentUpgradeTimeout = 60 * time.Second

// blobSize is the size of the parts of a binary that the hub sends.
const blobSize = 1 << 20

// UpgradeAgent tells the agent to become the build of this hub, in place,
// with its sessions, and waits until it is connected again. The agent uses
// a local file with the hash of the hub's binary, or asks for the binary
// (see sendBinary). It returns the agent's build. See "Agent upgrade" in
// design/SPEC.md.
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
	if !a.upgradable {
		return "", conflictError(fmt.Sprintf("agent %q does not accept upgrades in place: it was not started with --allow-self-upgrade", name))
	}
	if a.os != runtime.GOOS || a.arch != runtime.GOARCH {
		return "", conflictError(fmt.Sprintf("agent %q runs on %s/%s: the hub has only its own binary, for %s/%s",
			name, a.os, a.arch, runtime.GOOS, runtime.GOARCH))
	}
	sum, err := build.Sum()
	if err != nil {
		return "", err
	}
	select { // an answer to an earlier request
	case <-a.errs:
	default:
	}
	a.asked.Store(true)
	if err := a.conn.Send(wire.Frame{Type: wire.Upgrade, Build: sum}); err != nil {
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
			if cur.build != build.Short(sum) {
				return "", fmt.Errorf("agent %q is connected again with build %s, not %s", name, cur.build, build.Short(sum))
			}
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

// sendBinary answers the agent's need frame: it sends the binary of this
// hub in blob frames, if that is the build that the hub asked the agent to
// become. It does not block the reader of the agent's frames.
func (h *Hub) sendBinary(a *agentConn, want string) {
	sum, err := build.Sum()
	if err != nil || want != sum || !a.asked.Load() || !a.sending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.sending.Store(false)
		err := func() error {
			f, err := build.Open()
			if err != nil {
				return err
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			buf := make([]byte, blobSize)
			for left := st.Size(); ; {
				n, err := io.ReadFull(f, buf[:min(int64(blobSize), left)])
				if err != nil {
					return err
				}
				left -= int64(n)
				if err := a.conn.Send(wire.Frame{Type: wire.Blob, Build: sum, Bytes: buf[:n], Last: left == 0}); err != nil {
					return err
				}
				if left == 0 {
					log.Printf("agent %q: sent the binary of build %s (%d bytes)", a.name, build.Short(sum), st.Size())
					return nil
				}
			}
		}()
		if err != nil {
			select {
			case a.errs <- "the hub could not send its binary: " + err.Error():
			default:
			}
		}
	}()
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
