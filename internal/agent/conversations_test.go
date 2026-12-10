package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeStore writes one conversation file of a Claude store, and sets its
// modification time to age before now.
func writeStore(t *testing.T, dir, project, id string, age time.Duration, lines ...string) {
	t.Helper()
	p := filepath.Join(dir, "projects", project, id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestConversations(t *testing.T) {
	dir := t.TempDir()
	if list, err := Conversations(dir); err != nil || len(list) != 0 {
		t.Fatalf("no store: %v, %v; want an empty list", list, err)
	}
	user := func(cwd, text string) string {
		return `{"type":"user","isSidechain":false,"cwd":"` + cwd + `","message":{"role":"user","content":"` + text + `"}}`
	}
	// A name of the user wins over Claude's title; the last of each counts.
	writeStore(t, dir, "-work-a", "aaaa", 3*time.Hour,
		`{"type":"mode","mode":"normal","sessionId":"aaaa"}`,
		`{"type":"user","isMeta":true,"cwd":"/work/a","message":{"role":"user","content":"a caveat, not a prompt"}}`,
		`{"type":"user","cwd":"/work/a","message":{"role":"user","content":"<local-command-stdout>x</local-command-stdout>"}}`,
		user("/work/a", "first   question\\nof the user"),
		`{"type":"ai-title","aiTitle":"an-ai-title"}`,
		`{"type":"custom-title","customTitle":"old name"}`,
		user("/work/a", "second question"),
		`{"type":"custom-title","customTitle":"my name"}`,
		`{"type":"ai-title","aiTitle":"a-later-ai-title"}`,
		`this line is not JSON`)
	// Content in parts, and Claude's title only.
	writeStore(t, dir, "-work-b", "bbbb", time.Hour,
		`{"type":"user","cwd":"/work/b","message":{"role":"user","content":[{"type":"text","text":"`+strings.Repeat("é", 300)+`"}]}}`,
		`{"type":"ai-title","aiTitle":"b-title"}`)
	// Not conversations: no message, and the messages of a subagent.
	writeStore(t, dir, "-work-b", "empty", time.Minute, `{"type":"mode","mode":"normal"}`)
	writeStore(t, dir, "-work-b", "side", time.Minute,
		`{"type":"user","isSidechain":true,"cwd":"/work/b","message":{"role":"user","content":"task of a subagent"}}`)
	// A file in a directory of a conversation is not one.
	writeStore(t, dir, filepath.Join("-work-b", "bbbb", "subagents"), "agent-1", time.Minute, user("/work/b", "deep"))

	list, err := Conversations(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "bbbb" || list[1].ID != "aaaa" {
		t.Fatalf("list %+v, want bbbb then aaaa", list)
	}
	b, a := list[0], list[1]
	if a.Cwd != "/work/a" || a.Title != "my name" || a.Prompt != "first question of the user" {
		t.Errorf("aaaa: %+v", a)
	}
	if b.Cwd != "/work/b" || b.Title != "b-title" || b.Prompt != strings.Repeat("é", promptMax)+"…" {
		t.Errorf("bbbb: %+v", b)
	}
	if when, err := time.Parse(time.RFC3339, a.Modified); err != nil || time.Since(when) < 2*time.Hour {
		t.Errorf("aaaa modified %q (%v), want about 3 hours ago", a.Modified, err)
	}
}

// A long file: the agent reads its start and its end only, and still finds
// the directory, the first message and the last title.
func TestConversationsLongFile(t *testing.T) {
	dir := t.TempDir()
	filler := `{"type":"assistant","cwd":"/work/long","message":{"role":"assistant","content":"` + strings.Repeat("x", 1000) + `"}}`
	lines := []string{
		`{"type":"user","cwd":"/work/long","message":{"role":"user","content":"the first message"}}`,
		`{"type":"custom-title","customTitle":"early name"}`,
	}
	for range 3 * storeChunk / len(filler) {
		lines = append(lines, filler)
	}
	lines = append(lines, `{"type":"custom-title","customTitle":"late name"}`)
	writeStore(t, dir, "-work-long", "long", 0, lines...)
	list, err := Conversations(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Cwd != "/work/long" || list[0].Prompt != "the first message" || list[0].Title != "late name" {
		t.Errorf("list %+v", list)
	}
}

func TestConversationsLimit(t *testing.T) {
	dir := t.TempDir()
	for i := range maxConversations + 5 {
		id := "c" + strings.Repeat("0", 3-len(itoa(i))) + itoa(i)
		writeStore(t, dir, "-p", id, time.Duration(i)*time.Minute,
			`{"type":"user","cwd":"/p","message":{"role":"user","content":"hi"}}`)
	}
	list, err := Conversations(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != maxConversations || list[0].ID != "c000" {
		t.Errorf("%d conversations, the first is %q; want %d and c000 (the newest)", len(list), list[0].ID, maxConversations)
	}
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return itoa(i/10) + string(rune('0'+i%10))
}
