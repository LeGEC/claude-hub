// Package wire defines the agent <-> hub protocol: newline-delimited JSON frames.
package wire

import (
	"bufio"
	"encoding/json"
	"io"
	"sync"
)

// Frame types.
const (
	Hello   = "hello"
	Welcome = "welcome"
	Error   = "error"   // hub -> agent: connection refused
	Session = "session" // agent -> hub: announces an existing session
	Start   = "start"
	Input   = "input"
	Stop    = "stop"
	Event   = "event" // agent -> hub: one log entry
	// Version 2.
	Shutdown = "shutdown" // hub -> agent: kill the Claude processes and exit
	// Version 3. Error is then also agent -> hub: the upgrade was not done.
	Upgrade = "upgrade" // hub -> agent: become the binary of hash Build, in place
	Need    = "need"    // agent -> hub: send the binary of hash Build
	Blob    = "blob"    // hub -> agent: a part of that binary
	// Version 4.
	List          = "list"          // hub -> agent: list the conversations of Claude's store
	Conversations = "conversations" // agent -> hub: the answer to list, in Data ([]Conversation), or Error
	// Version 5: Upgradable in hello.
)

// Version is the protocol version of this build: see "Versions" in
// design/SPEC.md. The protocol changes only by addition, and a receiver
// ignores what it does not know. An agent that sends no version has 1.
const Version = 5

// Sources of a log entry (Frame.Src).
const (
	SrcClaude = "claude" // a line from claude's stdout
	SrcInput  = "input"  // a line written to claude's stdin
	SrcAgent  = "agent"  // the exit entry, always the last one
)

// Frame is one protocol message. Fields are used depending on Type.
type Frame struct {
	Type           string          `json:"type"`
	Agent          string          `json:"agent,omitempty"`
	Token          string          `json:"token,omitempty"`
	Host           string          `json:"host,omitempty"`
	Version        int             `json:"version,omitempty"`    // hello
	Build          string          `json:"build,omitempty"`      // hello: short hash of the agent's binary; upgrade, need, blob: the SHA-256 of the new one
	OS             string          `json:"os,omitempty"`         // hello: the platform of the agent
	Arch           string          `json:"arch,omitempty"`       // hello
	Upgradable     bool            `json:"upgradable,omitempty"` // hello: the agent accepts upgrade (--allow-self-upgrade)
	Session        string          `json:"session,omitempty"`
	Seq            int             `json:"seq,omitempty"`
	Time           int64           `json:"time,omitempty"` // event: when the agent logged it, Unix milliseconds (0: not known)
	Src            string          `json:"src,omitempty"`
	Cwd            string          `json:"cwd,omitempty"`
	Model          string          `json:"model,omitempty"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	Resume         string          `json:"resume,omitempty"`
	Resumes        string          `json:"resumes,omitempty"` // start, session: the hub session that this one continues
	Claude         string          `json:"claude,omitempty"`  // hello: the agent's default; start: the command for this session
	Data           json.RawMessage `json:"data,omitempty"`
	Bytes          []byte          `json:"bytes,omitempty"` // blob: the next part of the binary
	Last           bool            `json:"last,omitempty"`  // blob: the final part
	Error          string          `json:"error,omitempty"`
	Request        string          `json:"request,omitempty"` // list, conversations: the hub's name for the request
}

// Conversation is one conversation of Claude's own store on the agent's
// machine: what `claude --resume ID`, run in Cwd, can continue.
type Conversation struct {
	ID       string `json:"id"`                 // the Claude session id
	Cwd      string `json:"cwd"`                // the directory of the conversation
	Title    string `json:"title,omitempty"`    // its name (/rename), else Claude's own title
	Prompt   string `json:"prompt,omitempty"`   // the start of the first user message
	Modified string `json:"modified,omitempty"` // last change, RFC 3339 in UTC
}

// MaxLine is the largest frame or stream-json line accepted (tool results can be big).
const MaxLine = 64 << 20

// Conn reads and writes frames. Send is safe for concurrent use.
type Conn struct {
	sc *bufio.Scanner
	mu sync.Mutex
	w  io.Writer
	c  io.Closer
}

// NewConn wraps a byte stream. closer may be nil.
func NewConn(r io.Reader, w io.Writer, closer io.Closer) *Conn {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), MaxLine)
	return &Conn{sc: sc, w: w, c: closer}
}

// Send writes one frame.
func (c *Conn) Send(f Frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.w.Write(append(b, '\n'))
	return err
}

// Recv reads one frame. It returns io.EOF at the end of the stream.
func (c *Conn) Recv() (Frame, error) {
	var f Frame
	if !c.sc.Scan() {
		if err := c.sc.Err(); err != nil {
			return f, err
		}
		return f, io.EOF
	}
	err := json.Unmarshal(c.sc.Bytes(), &f)
	return f, err
}

// Close closes the underlying stream, if any.
func (c *Conn) Close() error {
	if c.c == nil {
		return nil
	}
	return c.c.Close()
}
