package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude-hub/internal/wire"
)

// Claude Code keeps each conversation in a file,
// CONFIG/projects/PROJECT/SESSION-ID.jsonl, with one JSON entry per line.
// This is Claude's own format, not a documented interface: the reader
// below takes what it knows and ignores the rest. See "History" in
// design/SPEC.md.

const (
	// maxConversations is how many conversations a list holds: the ones
	// that changed last.
	maxConversations = 200
	// storeChunk is how much of a file the agent reads at its start and at
	// its end. The directory and the first message are at the start; Claude
	// writes the title again near the end.
	storeChunk = 256 << 10
	promptMax  = 200 // characters of the first message
)

// claudeDir is Claude's configuration directory, as Claude finds it.
func claudeDir() (string, error) {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

// answerList sends the conversations of Claude's store, or the error.
func answerList(conn *wire.Conn, request string) {
	answer := wire.Frame{Type: wire.Conversations, Request: request}
	dir, err := claudeDir()
	var list []wire.Conversation
	if err == nil {
		list, err = Conversations(dir)
	}
	if err != nil {
		answer.Error = err.Error()
	} else {
		answer.Data, _ = json.Marshal(list)
	}
	_ = conn.Send(answer)
}

// Conversations lists the conversations in the Claude configuration
// directory dir, the last changed first, at most maxConversations. A
// directory with no store gives an empty list.
func Conversations(dir string) ([]wire.Conversation, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "projects", "*", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	type file struct {
		path string
		info os.FileInfo
	}
	var files []file
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			files = append(files, file{p, info})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].info.ModTime().After(files[j].info.ModTime()) })
	list := []wire.Conversation{}
	for _, f := range files {
		if len(list) == maxConversations {
			break
		}
		c, ok := readConversation(f.path, f.info.Size())
		if !ok {
			continue
		}
		c.ID = strings.TrimSuffix(filepath.Base(f.path), ".jsonl")
		c.Modified = f.info.ModTime().UTC().Format(time.RFC3339)
		list = append(list, c)
	}
	return list, nil
}

// storeEntry is what the agent reads of one entry of a conversation file.
type storeEntry struct {
	Type        string `json:"type"`
	Cwd         string `json:"cwd"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	CustomTitle string `json:"customTitle"`
	AITitle     string `json:"aiTitle"`
	Message     struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// readConversation reads the start and the end of a conversation file. It
// reports false for a file that holds no conversation that Claude can
// resume: no message of the user or of Claude, or the messages of a
// subagent.
func readConversation(path string, size int64) (wire.Conversation, bool) {
	var c wire.Conversation
	f, err := os.Open(path)
	if err != nil {
		return c, false
	}
	defer f.Close()
	head, err := readChunk(f, 0, min(size, storeChunk))
	if err != nil {
		return c, false
	}
	if size > storeChunk { // the last line can be cut
		head = head[:strings.LastIndexByte(head, '\n')+1]
	}
	messages := false
	var custom, ai string
	scan := func(chunk string, start bool) bool {
		for _, line := range strings.Split(chunk, "\n") {
			var e storeEntry
			if json.Unmarshal([]byte(line), &e) != nil {
				continue
			}
			switch e.Type {
			case "user", "assistant":
				if e.IsSidechain {
					return false
				}
				messages = true
				if c.Cwd == "" {
					c.Cwd = e.Cwd
				}
				if start && c.Prompt == "" && e.Type == "user" && !e.IsMeta {
					c.Prompt = promptOf(e.Message.Content)
				}
			case "custom-title":
				custom = e.CustomTitle
			case "ai-title":
				ai = e.AITitle
			}
		}
		return true
	}
	if !scan(head, true) {
		return c, false
	}
	if size > storeChunk {
		tail, err := readChunk(f, max(size-storeChunk, storeChunk), size)
		if err != nil {
			return c, false
		}
		if !scan(tail, false) { // a first line that is cut is not JSON: ignored
			return c, false
		}
	}
	c.Title = custom
	if c.Title == "" {
		c.Title = ai
	}
	return c, messages && c.Cwd != ""
}

func readChunk(f *os.File, from, to int64) (string, error) {
	b := make([]byte, to-from)
	if _, err := f.ReadAt(b, from); err != nil && err != io.EOF {
		return "", fmt.Errorf("%s: %w", f.Name(), err)
	}
	return string(b), nil
}

// promptOf is the start of a user message, on one line. A message that is
// not the user's text (the output of a local command, a tool result) gives
// nothing.
func promptOf(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) != nil {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(content, &parts) != nil {
			return ""
		}
		for _, p := range parts {
			if p.Type == "text" {
				text = p.Text
				break
			}
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	if strings.HasPrefix(text, "<") { // <local-command-stdout>, <command-name>, ...
		return ""
	}
	if r := []rune(text); len(r) > promptMax {
		text = string(r[:promptMax]) + "…"
	}
	return text
}
