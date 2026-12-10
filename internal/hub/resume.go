package hub

import "fmt"

// ResumeSession starts a new session that continues an ended one: on the
// same agent, in the same directory, with the same command, and with
// claude's --resume on the Claude session. The model and the permission
// mode are the last ones of the ended session. The new session names the
// ended one in its "resumes" field. It returns the new session id.
//
// A session that was resumed and ended before its first message has no
// Claude session id of its own (claude reports it in init, after the first
// message): the id, the model and the mode then come from the session that
// it continues.
func (h *Hub) ResumeSession(id string) (string, error) {
	h.mu.Lock()
	s := h.sessions[id]
	if s == nil {
		h.mu.Unlock()
		return "", fmt.Errorf("session %q: %w", id, errNotFound)
	}
	if !s.exited {
		h.mu.Unlock()
		return "", conflictError("the session has not ended: there is nothing to resume")
	}
	for _, other := range h.sessions {
		if other.resumes == id && !other.exited {
			h.mu.Unlock()
			return "", conflictError(fmt.Sprintf("session %s already continues this session", other.id))
		}
	}
	if h.agents[s.agent] == nil {
		h.mu.Unlock()
		return "", conflictError(fmt.Sprintf("agent %q is not connected", s.agent))
	}
	o := StartOptions{Agent: s.agent, Cwd: s.cwd, Claude: s.claude, Resumes: id}
	seen := map[string]bool{}
	for p := s; p != nil && !seen[p.id]; p = h.sessions[p.resumes] {
		seen[p.id] = true
		if o.Resume == "" {
			o.Resume = p.claudeSessionID
		}
		if o.Resume == "" {
			o.Resume = p.resume
		}
		if o.Model == "" {
			o.Model = p.model
		}
		if o.PermissionMode == "" {
			o.PermissionMode = p.permissionMode
		}
	}
	h.mu.Unlock()
	if o.Resume == "" {
		return "", conflictError("the session has no Claude session id: nothing to resume")
	}
	return h.StartSession(o)
}
