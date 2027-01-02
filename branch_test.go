package oar

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// echo answers with how many messages it got and the prompt it answers.
type echo struct{}

func (echo) Stream(_ context.Context, req Request, _ func(Delta)) (Response, error) {
	var all []string
	for _, m := range req.Messages {
		if m.Role == "user" {
			all = append(all, m.Content[0].Text)
		}
	}
	text := fmt.Sprintf("%s|%d|%s", req.System, len(req.Messages), strings.Join(all, ","))
	return Response{StopReason: "end_turn", Message: Message{Role: "assistant", Content: []Block{{Type: "text", Text: text}}}}, nil
}

func trunk(t *testing.T, keep int) *Trunk {
	t.Helper()
	open := []Message{{Role: "user", Content: []Block{{Type: "text", Text: "open"}}}, {Role: "assistant", Content: []Block{{Type: "text", Text: "ok"}}}}
	tr, err := NewTrunk(context.Background(), Config{Client: echo{}, Model: "anthropic:haiku"}, "sys", open, keep)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestBranchRollsAndKeepsOpening(t *testing.T) {
	b := trunk(t, 2).Branch()
	var got string
	for i := 1; i <= 5; i++ {
		got, _ = b.Say(context.Background(), fmt.Sprint("p", i))
	}
	// opening (2) + 2 kept turns (4) + the prompt
	if got != "sys|7|open,p3,p4,p5" {
		t.Errorf("got %q", got)
	}
	if h := b.History(); len(h) != 6 || h[0].Content[0].Text != "open" {
		t.Errorf("history %d", len(h))
	}
}

func TestBranchesApartAndConcurrent(t *testing.T) {
	tr := trunk(t, 3)
	var wg sync.WaitGroup
	bs := make([]*Branch, 20)
	for i := range bs {
		bs[i] = tr.Branch()
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := bs[i].Say(context.Background(), fmt.Sprintf("b%d.%d", i, j)); err != nil {
					t.Error(err)
				}
				_ = bs[i].History()
			}
		}(i)
	}
	// two Says on one branch at once take turns
	wg.Add(2)
	shared := tr.Branch()
	for k := 0; k < 2; k++ {
		go func() { defer wg.Done(); shared.Say(context.Background(), "s") }()
	}
	wg.Wait()
	if n := len(shared.History()); n != 6 {
		t.Errorf("shared branch has %d messages, want 6", n)
	}
	for i, b := range bs {
		for _, m := range b.History()[2:] {
			if m.Role == "user" && !strings.HasPrefix(m.Content[0].Text, fmt.Sprintf("b%d.", i)) {
				t.Errorf("branch %d sees %q", i, m.Content[0].Text)
			}
		}
	}
}

func TestAlias(t *testing.T) {
	for in, want := range map[string]string{"anthropic:haiku": "claude-haiku-5-5", "anthropic:opus:high": "claude-opus-5-6", "anthropic/sonnet": "claude-sonnet-5-6", "claude-x": "claude-x",
		"sonnet": "claude-sonnet-5-6", "opus": "claude-opus-5-6", "haiku:low": "claude-haiku-5-5", "claude-opus-5-5": "claude-opus-5-5", "": DefaultModel} {
		if got, _ := ModelID(in); got != want {
			t.Errorf("ModelID(%q) = %q, want %q", in, got, want)
		}
	}
	if a := Alias("opus:high"); a != "claude-opus-5-6:high" {
		t.Errorf("Alias(opus:high) = %q", a)
	}
	if _, _, m, err := Ref("sonnet", nil, nil); err != nil || mustID(m) != "claude-sonnet-5-6" {
		t.Errorf("Ref(sonnet) = %q, %v", m, err)
	}
	if b := thinkingOf(Config{Model: "anthropic:opus:high", Thinking: "model"}); b != 16384 {
		t.Errorf("thinking %d", b)
	}
}

// thinker answers with a thinking block signed by the prompts before it,
// and fails like the API when a thinking block comes after a prefix other
// than the one it was signed for.
type thinker struct{ sent *[]Request }

func (k thinker) Stream(_ context.Context, req Request, _ func(Delta)) (Response, error) {
	*k.sent = append(*k.sent, req)
	var prefix []string
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == "thinking" && b.Signature != strings.Join(prefix, ",") {
				return Response{}, fmt.Errorf("thinking %q bound to a different conversation", b.Signature)
			}
			if b.Type == "text" && m.Role == "user" {
				prefix = append(prefix, b.Text)
			}
		}
	}
	last := req.Messages[len(req.Messages)-1].Content[0].Text
	return Response{StopReason: "end_turn", Message: Message{Content: []Block{
		{Type: "thinking", Thinking: "hm", Signature: strings.Join(prefix, ",")},
		{Type: "text", Text: "re " + last}}}}, nil
}

func TestBranchTrimDropsThinking(t *testing.T) {
	var sent []Request
	tr, err := NewTrunk(context.Background(), Config{Client: thinker{&sent}, Model: "anthropic:haiku"}, "sys", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	b := tr.Branch()
	for i := 1; i <= 5; i++ {
		if _, err := b.Say(context.Background(), fmt.Sprint("p", i)); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	h := b.History()
	if len(h) != 4 || h[1].Content[0].Text != "re p4" || h[3].Content[0].Text != "re p5" || len(h[3].Content) != 1 {
		t.Errorf("history %+v", h)
	}
	// before the cap, the thinking goes back as it came
	if c := sent[1].Messages[1].Content; len(c) != 2 || c[0].Type != "thinking" {
		t.Errorf("turn 2 got %+v", c)
	}
	// an unfinished tool-use exchange keeps its thinking
	call := Message{Role: "assistant", Content: []Block{{Type: "thinking", Signature: "s"}, {Type: "tool_use", ID: "1"}}}
	res := Message{Role: "user", Content: []Block{{Type: "tool_result", ToolUseID: "1"}}}
	if got := withoutThinking([]Message{h[0], h[1], call, res}); len(got[2].Content) != 2 {
		t.Errorf("open exchange lost its thinking")
	}
}

func mustID(m string) string { id, _ := ModelID(m); return id }
