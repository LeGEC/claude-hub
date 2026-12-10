package hub

import (
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"claude-hub/internal/wire"
)

// listTimeout is how long the hub waits for an agent's list of conversations.
var listTimeout = 5 * time.Second

// ConversationInfo is one past conversation, and the agent that holds it.
type ConversationInfo struct {
	Agent string `json:"agent"`
	wire.Conversation
	// Session is the last hub session that ran this conversation on this
	// agent, if the hub knows one.
	Session string `json:"session"`
}

// AgentNote says why the list has nothing from the store of an agent.
type AgentNote struct {
	Agent string `json:"agent"`
	Error string `json:"error"`
}

// History is the answer of Conversations.
type History struct {
	Conversations []ConversationInfo `json:"conversations"`
	// Skipped names the connected agents that gave no list. Their
	// conversations are only the ones that the hub has seen in a session.
	Skipped []AgentNote `json:"skipped"`
}

// Conversations lists the past conversations: for each connected agent,
// the ones of Claude's store on its machine, and, for every agent, the
// ones that the hub has seen in a session. The last changed come first;
// the ones with no date (known from a session only) come last. See
// "History" in design/SPEC.md.
func (h *Hub) Conversations() History {
	h.mu.Lock()
	agents := make([]*agentConn, 0, len(h.agents))
	for _, a := range h.agents {
		agents = append(agents, a)
	}
	h.mu.Unlock()
	sort.Slice(agents, func(i, j int) bool { return agents[i].name < agents[j].name })

	lists := make([][]wire.Conversation, len(agents))
	errs := make([]error, len(agents))
	var wg sync.WaitGroup
	for i, a := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lists[i], errs[i] = h.listAgent(a)
		}()
	}
	wg.Wait()

	out := History{Conversations: []ConversationInfo{}, Skipped: []AgentNote{}}
	index := map[[2]string]int{} // agent, Claude session id -> place in out.Conversations
	for i, a := range agents {
		if errs[i] != nil {
			out.Skipped = append(out.Skipped, AgentNote{Agent: a.name, Error: errs[i].Error()})
		}
		for _, c := range lists[i] {
			index[[2]string{a.name, c.ID}] = len(out.Conversations)
			out.Conversations = append(out.Conversations, ConversationInfo{Agent: a.name, Conversation: c})
		}
	}
	sort.SliceStable(out.Conversations, func(i, j int) bool {
		return out.Conversations[i].Modified > out.Conversations[j].Modified
	})
	for i, c := range out.Conversations {
		index[[2]string{c.Agent, c.ID}] = i
	}

	// What the hub has seen itself: the session of a conversation, and the
	// conversations that no agent listed (an agent of an older build, or
	// one that is not connected).
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range h.order {
		s := h.sessions[id]
		if s.claudeSessionID == "" {
			continue
		}
		key := [2]string{s.agent, s.claudeSessionID}
		i, known := index[key]
		if !known {
			i = len(out.Conversations)
			index[key] = i
			out.Conversations = append(out.Conversations, ConversationInfo{Agent: s.agent,
				Conversation: wire.Conversation{ID: s.claudeSessionID, Cwd: s.cwd}})
		}
		c := &out.Conversations[i]
		c.Session = s.id // the last one wins
		if s.title != "" {
			c.Title = s.title
		}
	}
	return out
}

// listAgent asks one agent for the conversations of its store.
func (h *Hub) listAgent(a *agentConn) ([]wire.Conversation, error) {
	if err := a.needVersion(4); err != nil {
		return nil, err
	}
	request := NewToken()[:8]
	ch := make(chan wire.Frame, 1)
	h.mu.Lock()
	if a.lists == nil {
		a.lists = map[string]chan wire.Frame{}
	}
	a.lists[request] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(a.lists, request)
		h.mu.Unlock()
	}()
	if err := a.conn.Send(wire.Frame{Type: wire.List, Request: request}); err != nil {
		return nil, err
	}
	select {
	case f := <-ch:
		if f.Error != "" {
			return nil, fmt.Errorf("agent %q: %s", a.name, f.Error)
		}
		var list []wire.Conversation
		if err := json.Unmarshal(f.Data, &list); err != nil {
			return nil, fmt.Errorf("agent %q: bad list: %w", a.name, err)
		}
		return list, nil
	case <-time.After(listTimeout):
		return nil, fmt.Errorf("agent %q did not answer in %s", a.name, listTimeout)
	}
}
