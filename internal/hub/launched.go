package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"

	"claude-hub/internal/wire"
)

// Launched is an entry of the launched-agents file: an agent that the hub
// started, and how to start it again. A detached agent keeps its sessions
// when the hub goes away; the next hub attaches to it again.
type Launched struct {
	Name    string     `json:"name"`
	Command []string   `json:"command,omitempty"` // --launch
	VK      *VKOptions `json:"vk,omitempty"`      // --vk, POST /api/vk
}

// launchedList reads the launched-agents file. h.fileMu must be held.
func (h *Hub) launchedList() []Launched {
	var list []Launched
	if data, err := os.ReadFile(h.cfg.LaunchedFile); err == nil {
		_ = json.Unmarshal(data, &list)
	}
	return list
}

// saveLaunched replaces the file (it can hold commands: mode 0600).
// h.fileMu must be held.
func (h *Hub) saveLaunched(list []Launched) {
	data, _ := json.Marshal(list)
	tmp := h.cfg.LaunchedFile + ".tmp"
	err := os.WriteFile(tmp, data, 0o600)
	if err == nil {
		err = os.Rename(tmp, h.cfg.LaunchedFile)
	}
	if err != nil {
		log.Printf("launched-agents file: %v", err)
	}
}

// remember records how to start the agent again.
func (h *Hub) remember(l Launched) {
	if h.cfg.LaunchedFile == "" {
		return
	}
	h.fileMu.Lock()
	defer h.fileMu.Unlock()
	list := slices.DeleteFunc(h.launchedList(), func(o Launched) bool { return o.Name == l.Name })
	h.saveLaunched(append(list, l))
}

// forget removes the agent from the file, and reports whether it was there.
func (h *Hub) forget(name string) bool {
	if h.cfg.LaunchedFile == "" {
		return false
	}
	h.fileMu.Lock()
	defer h.fileMu.Unlock()
	list := h.launchedList()
	kept := slices.DeleteFunc(slices.Clone(list), func(o Launched) bool { return o.Name == name })
	if len(kept) == len(list) {
		return false
	}
	h.saveLaunched(kept)
	return true
}

// RestoreLaunched starts the agents of the launched-agents file again,
// except the ones in skip (the caller starts them) and the ones that are
// connected. It does not wait for them.
func (h *Hub) RestoreLaunched(ctx context.Context, skip []string) {
	if h.cfg.LaunchedFile == "" {
		return
	}
	h.fileMu.Lock()
	list := h.launchedList()
	h.fileMu.Unlock()
	for _, l := range list {
		h.mu.Lock()
		_, connected := h.agents[l.Name]
		h.mu.Unlock()
		if connected || slices.Contains(skip, l.Name) {
			continue
		}
		log.Printf("launched agent %q: starting it again", l.Name)
		go func() {
			var err error
			switch {
			case l.VK != nil:
				_, err = h.AddVK(*l.VK)
			case len(l.Command) > 0:
				err = h.Launch(ctx, l.Name, l.Command)
			default:
				h.forget(l.Name)
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("launched agent %q: %v", l.Name, err)
			}
		}()
	}
}

// errTooOld means that the agent does not know the frame that an operation needs.
var errTooOld = errors.New("the agent is too old")

// needVersion refuses an operation on an agent whose protocol version is below v.
func (a *agentConn) needVersion(v int) error {
	if a.version < v {
		return fmt.Errorf("%w: agent %q has protocol version %d, this needs %d", errTooOld, a.name, a.version, v)
	}
	return nil
}

// StopAgent tells the agent to kill its sessions and exit, and removes it
// from the launched-agents file.
func (h *Hub) StopAgent(name string) error {
	h.mu.Lock()
	a := h.agents[name]
	h.mu.Unlock()
	if a == nil {
		if h.forget(name) {
			return nil
		}
		return fmt.Errorf("agent %q: %w", name, errNotFound)
	}
	if err := a.needVersion(2); err != nil {
		return err
	}
	h.forget(name)
	return a.conn.Send(wire.Frame{Type: wire.Shutdown})
}
