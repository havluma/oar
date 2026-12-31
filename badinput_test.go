package oar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A write without "content" or an edit without "newText" is refused, not
// read as an empty string; an explicit "" stays allowed.
func TestMissingKeysDestroyNothing(t *testing.T) {
	root := t.TempDir()
	tools := Tools(Guard{Root: root}, os.Environ(), nil)
	f := filepath.Join(root, "f.txt")
	_ = os.WriteFile(f, []byte("one\n"), 0o644)
	_, err := run(t, tools, "write", map[string]string{"path": "f.txt"})
	if err == nil || !strings.Contains(err.Error(), "content") {
		t.Errorf("write without content: %v", err)
	}
	_, err = run(t, tools, "edit", map[string]any{"path": "f.txt", "edits": []map[string]string{{"oldText": "one"}}})
	if err == nil || !strings.Contains(err.Error(), "newText") {
		t.Errorf("edit without newText: %v", err)
	}
	if b, _ := os.ReadFile(f); string(b) != "one\n" {
		t.Errorf("a refused call changed the file: %q", b)
	}
	if _, err = run(t, tools, "edit", map[string]any{"path": "f.txt", "edits": []map[string]string{{"oldText": "one", "newText": ""}}}); err != nil {
		t.Errorf("explicit empty newText: %v", err)
	}
	if _, err = run(t, tools, "write", map[string]string{"path": "f.txt", "content": ""}); err != nil {
		t.Errorf("explicit empty content: %v", err)
	}
}

// A tool_use whose input is no JSON object (cut off, malformed, a string, an
// array) must not reach the history as it is: the next request would hold an
// invalid block and the API would refuse every later call (400 "Input should
// be an object"). It is kept as {} and answered with an error result.
func TestLoopBadToolInput(t *testing.T) {
	for _, raw := range []string{`{"path": "a", "edits": [{"oldText"`, `"just a string"`, `[1,2]`, `null`, `42`} {
		bad := Response{Message: Message{Role: "assistant", Content: []Block{{Type: "tool_use", ID: "t1", Name: "read", Input: json.RawMessage(raw)}}}, StopReason: "tool_use"}
		m := &fakeModel{steps: []Response{bad, says("ok")}}
		log := &Log{Path: File(t.TempDir(), "c1")}
		l := &loop{Model: m, ModelID: "claude-haiku-5-5", Tools: Tools(Guard{Root: t.TempDir()}, nil, nil), Log: log}
		final, err := l.turn(context.Background(), "go", nil, func(Event) {})
		if err != nil || final != "ok" {
			t.Fatalf("%s: final %q, %v", raw, final, err)
		}
		if len(m.reqs) != 2 {
			t.Fatalf("%s: %d model calls", raw, len(m.reqs))
		}
		msgs := m.reqs[1].Messages
		for _, msg := range msgs {
			for _, b := range msg.Content {
				if b.Type == "tool_use" && string(b.Input) != "{}" {
					t.Errorf("%s: history keeps input %q", raw, b.Input)
				}
			}
		}
		// what goes to the API: every block an object
		wire, err := json.Marshal(cacheLast(msgs, map[string]string{"type": "ephemeral"}))
		if err != nil || strings.Contains(string(wire), "null") {
			t.Errorf("%s: request body: %s %v", raw, wire, err)
		}
		res := msgs[len(msgs)-1].Content[0]
		if res.Type != "tool_result" || !res.IsError || !strings.Contains(res.Content, "not a valid JSON object") {
			t.Errorf("%s: the model was not told: %+v", raw, res)
		}
		readLines(t, log.Path) // the log stays one JSON object per line
	}
}
