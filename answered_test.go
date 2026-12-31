package oar

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// answered fails unless every tool_use in msgs is answered in the message
// right after it, and every tool_result answers a call right before it.
func answered(t *testing.T, msgs []Message) {
	t.Helper()
	for i, m := range msgs {
		if i > 0 && m.Role == msgs[i-1].Role {
			t.Errorf("messages %d and %d are both %s", i-1, i, m.Role)
		}
		for _, b := range m.Content {
			switch b.Type {
			case "tool_use":
				ok := false
				if i+1 < len(msgs) {
					for _, r := range msgs[i+1].Content {
						ok = ok || (r.Type == "tool_result" && r.ToolUseID == b.ID)
					}
				}
				if !ok {
					t.Errorf("messages.%d: tool_use %s without tool_result", i, b.ID)
				}
			case "tool_result":
				ok := false
				if i > 0 {
					for _, c := range msgs[i-1].Content {
						ok = ok || (c.Type == "tool_use" && c.ID == b.ToolUseID)
					}
				}
				if !ok {
					t.Errorf("messages.%d: tool_result %s without its tool_use", i, b.ToolUseID)
				}
			}
		}
	}
}

// A turn stopped after its tools ran keeps their results: the next turn
// does not send a call without its result.
func TestStoppedTurnKeepsResults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	m := &fakeModel{steps: []Response{calls("", "t1", "keep", map[string]any{"list": true})}}
	l := &loop{Model: m, ModelID: "claude-haiku-5-5", Tools: []Tool{{Def: ToolDef{Name: "keep"}, Run: func(context.Context, json.RawMessage) (string, error) {
		cancel() // stopped while the tool runs
		return "ok", nil
	}}}}
	if _, err := l.turn(ctx, "first", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("not stopped: %v", err)
	}
	answered(t, l.Messages)
	if _, err := l.turn(context.Background(), "second", nil, nil); err != nil {
		t.Fatal(err)
	}
	answered(t, m.reqs[len(m.reqs)-1].Messages)
}

// A conversation resumed after a stop, then resumed again: the call left
// unanswered in its middle is answered, a stray result dropped.
func TestCloseCallsInTheMiddle(t *testing.T) {
	use := func(id string) Message {
		return Message{Role: "assistant", Content: []Block{{Type: "tool_use", ID: id, Name: "bash"}}}
	}
	text := func(s string) Message { return Message{Role: "user", Content: []Block{{Type: "text", Text: s}}} }
	result := func(id string) Block { return Block{Type: "tool_result", ToolUseID: id, Content: "ok"} }
	two := Message{Role: "assistant", Content: []Block{{Type: "tool_use", ID: "b1", Name: "bash"}, {Type: "tool_use", ID: "b2", Name: "bash"}}}
	msgs := []Message{
		text("task"),
		use("a1"),
		text("go on"), // a1 never got its result
		two,
		{Role: "user", Content: []Block{result("b1"), result("zz")}}, // b2 missing, zz stray
		use("c1"), // the end
	}
	got := closeCalls(msgs)
	answered(t, got)
	if len(got) != 7 {
		t.Errorf("%d messages: %+v", len(got), got)
	}
	if c := got[2].Content; len(c) != 2 || c[0].ToolUseID != "a1" || !c[0].IsError || c[1].Text != "go on" {
		t.Errorf("a1 is not answered before the text: %+v", c)
	}
	if c := got[4].Content; len(c) != 2 || c[0].ToolUseID+c[1].ToolUseID != "b2b1" || c[1].IsError {
		t.Errorf("b1, b2: %+v", c)
	}
	answered(t, closeCalls(got)) // and again, the same
}
