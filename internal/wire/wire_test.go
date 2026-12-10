package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestRoundTripAndBigFrame(t *testing.T) {
	var buf bytes.Buffer
	c := NewConn(nil, &buf, nil)
	big := `"` + strings.Repeat("x", 1<<20) + `"` // larger than bufio's default token size
	for _, f := range []Frame{
		{Type: Hello, Agent: "a", Token: "t"},
		{Type: Event, Session: "s", Data: json.RawMessage(big)},
	} {
		if err := c.Send(f); err != nil {
			t.Fatal(err)
		}
	}
	r := NewConn(&buf, nil, nil)
	f, err := r.Recv()
	if err != nil || f.Type != Hello || f.Agent != "a" || f.Token != "t" {
		t.Fatalf("hello = %+v, %v", f, err)
	}
	f, err = r.Recv()
	if err != nil || f.Session != "s" || string(f.Data) != big {
		t.Fatalf("event: session %q, %d bytes, %v", f.Session, len(f.Data), err)
	}
	if _, err := r.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("end: %v, want EOF", err)
	}
}

func TestRecvRejectsGarbage(t *testing.T) {
	r := NewConn(strings.NewReader("not json\n"), nil, nil)
	if _, err := r.Recv(); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSendRejectsInvalidData(t *testing.T) {
	c := NewConn(nil, io.Discard, nil)
	if err := c.Send(Frame{Type: Event, Data: json.RawMessage("{oops")}); err == nil {
		t.Fatal("invalid JSON data accepted")
	}
}
