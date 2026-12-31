package oar

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeModel answers with its steps in turn and records what it was asked.
type fakeModel struct {
	mu    sync.Mutex
	steps []Response
	reqs  []Request
	// before is called before step i is answered.
	before func(i int)
}

func (f *fakeModel) Stream(_ context.Context, req Request, on func(Delta)) (Response, error) {
	f.mu.Lock()
	i := len(f.reqs)
	// what was sent, as it was then (the loop appends to it later)
	req.Messages = append([]Message(nil), req.Messages...)
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.before != nil {
		f.before(i)
	}
	if i >= len(f.steps) {
		return Response{Message: Message{Role: "assistant", Content: []Block{{Type: "text", Text: "done"}}}, StopReason: "end_turn"}, nil
	}
	r := f.steps[i]
	for _, b := range r.Message.Content {
		if on == nil {
			break
		}
		switch b.Type {
		case "text":
			on(Delta{Text: b.Text})
		case "tool_use":
			on(Delta{Tool: b.Name})
		case "thinking":
			on(Delta{Thinking: b.Thinking})
		}
	}
	return r, nil
}

// events records a turn's events.
type events struct{ list []Event }

func (e *events) add(ev Event) { e.list = append(e.list, ev) }

func (e *events) kinds() string {
	var k []string
	for _, x := range e.list {
		k = append(k, string(x.Type))
	}
	return strings.Join(k, " ")
}

func (e *events) find(t EventType) Event {
	for _, x := range e.list {
		if x.Type == t {
			return x
		}
	}
	return Event{}
}

func readLines(t *testing.T, path string) []Line {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []Line
	for _, raw := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var l Line
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatalf("not one JSON object per line: %q", raw)
		}
		out = append(out, l)
	}
	return out
}

func says(text string) Response {
	return Response{Message: Message{Role: "assistant", Content: []Block{{Type: "text", Text: text}}}, StopReason: "end_turn", Usage: Usage{In: 100, Out: 10}}
}

func calls(text, id, tool string, args any) Response {
	b, _ := json.Marshal(args)
	r := Response{Message: Message{Role: "assistant"}, StopReason: "tool_use", Usage: Usage{In: 100, Out: 10}}
	if text != "" {
		r.Message.Content = append(r.Message.Content, Block{Type: "text", Text: text})
	}
	r.Message.Content = append(r.Message.Content, Block{Type: "tool_use", ID: id, Name: tool, Input: b})
	return r
}

// The tool loop: the model calls a tool, gets its result, answers.
func TestLoopRunsTools(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "notes.txt"), []byte("the answer is 42"), 0o644)
	m := &fakeModel{steps: []Response{
		calls("I read the notes.", "t1", "read", map[string]string{"path": "notes.txt"}),
		calls("", "t2", "read", map[string]string{"path": "../../etc/passwd"}),
		says("It is 42."),
	}}
	log := &Log{Path: File(t.TempDir(), "c1")}
	l := &loop{Model: m, ModelID: "claude-haiku-5-5", Tools: Tools(Guard{Root: root}, nil, nil), Log: log}
	var ev events
	final, err := l.turn(context.Background(), "What is the answer?", nil, ev.add)
	if err != nil || final != "It is 42." {
		t.Fatalf("final %q, %v", final, err)
	}
	if len(m.reqs) != 3 {
		t.Fatalf("%d model calls", len(m.reqs))
	}
	last := m.reqs[1].Messages[len(m.reqs[1].Messages)-1]
	if last.Role != "user" || last.Content[0].Type != "tool_result" || last.Content[0].Content != "the answer is 42" {
		t.Errorf("the tool's result did not reach the model: %+v", last)
	}
	refused := m.reqs[2].Messages[len(m.reqs[2].Messages)-1].Content[0]
	if !refused.IsError || !strings.Contains(refused.Content, "refused") {
		t.Errorf("a path outside was not refused: %+v", refused)
	}
	if got := ev.kinds(); got != "message_start text tool_call message_end tool_start tool_end message_start tool_call message_end tool_start tool_end message_start text message_end" {
		t.Errorf("events: %s", got)
	}
	if e := ev.list[4]; e.Tool != "read" || string(e.Args) != `{"path":"notes.txt"}` || ev.list[5].Text != "the answer is 42" || ev.list[5].IsError {
		t.Errorf("tool events: %+v %+v", e, ev.list[5])
	}
	if e := ev.list[10]; !e.IsError || !strings.Contains(e.Text, "refused") {
		t.Errorf("the refused read: %+v", e)
	}
	// its conversation, one line per event
	got := ""
	for _, l := range readLines(t, log.Path) {
		got += l.Ev + " "
	}
	if got != "user assistant usage result assistant usage result assistant usage " {
		t.Errorf("conversation: %s", got)
	}
}

// A message added while the turn runs reaches the model before its next
// step, and is marked as arrived.
func TestLoopTakesAddedMessages(t *testing.T) {
	root := t.TempDir()
	add := make(chan Added, 4)
	m := &fakeModel{steps: []Response{
		calls("", "t1", "bash", map[string]string{"command": "echo working"}),
		says("Done, and the docs too."),
	}}
	m.before = func(i int) {
		if i == 0 {
			add <- Added{ID: "m7", Text: "also check the docs"}
		}
	}
	l := &loop{Model: m, ModelID: "claude-haiku-5-5", Tools: Tools(Guard{Root: root}, nil, nil)}
	var ev events
	if _, err := l.turn(context.Background(), "build it", add, ev.add); err != nil {
		t.Fatal(err)
	}
	msg := m.reqs[1].Messages[len(m.reqs[1].Messages)-1]
	if len(msg.Content) != 2 || msg.Content[0].Type != "tool_result" || msg.Content[1].Text != "also check the docs" {
		t.Errorf("the added message did not reach the next step: %+v", msg)
	}
	if !strings.Contains(ev.kinds(), "tool_end added message_start") || ev.find(EventAdded).ID != "m7" {
		t.Errorf("no added event: %s", ev.kinds())
	}
	if len(l.Decisions) != 1 {
		t.Errorf("decisions: %v", l.Decisions)
	}
}

// A message that comes after the model's last answer starts another step
// instead of being lost.
func TestLoopGoesOnForALateMessage(t *testing.T) {
	add := make(chan Added, 1)
	m := &fakeModel{steps: []Response{says("first"), says("second")}}
	m.before = func(i int) {
		if i == 0 {
			add <- Added{ID: "x", Text: "one more thing"}
		}
	}
	l := &loop{Model: m, ModelID: "m"}
	final, err := l.turn(context.Background(), "go", add, nil)
	if err != nil || final != "second" || len(m.reqs) != 2 {
		t.Errorf("final %q after %d calls, %v", final, len(m.reqs), err)
	}
}

func TestLoopStopsAfterMaxSteps(t *testing.T) {
	var steps []Response
	for i := 0; i < 5; i++ {
		steps = append(steps, calls("", "t", "bash", map[string]string{"command": "true"}))
	}
	l := &loop{Model: &fakeModel{steps: steps}, ModelID: "m", MaxSteps: 3, Tools: Tools(Guard{Root: t.TempDir()}, nil, nil)}
	if _, err := l.turn(context.Background(), "go", nil, nil); err == nil || !strings.Contains(err.Error(), "3 steps") {
		t.Errorf("err %v", err)
	}
}

// The question tool: asked by the agent; its answer is a
// decision compaction keeps.
func TestQuestionTool(t *testing.T) {
	var got Question
	ask := func(q Question) (string, error) { got = q; return "The answer: go with Valid until", nil }
	m := &fakeModel{steps: []Response{
		calls("", "q1", "question", map[string]string{"question": "Valid until or Expires?", "why": "shown to staff", "default": "Valid until", "urgency": "low"}),
		says("ok"),
	}}
	l := &loop{Model: m, ModelID: "m", Tools: Tools(Guard{Root: t.TempDir()}, nil, ask)}
	if _, err := l.turn(context.Background(), "name the column", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got.Text != "Valid until or Expires?" || got.Default != "Valid until" || got.Urgency != "low" {
		t.Errorf("asked %+v", got)
	}
	if len(l.Decisions) != 1 || !strings.Contains(l.Decisions[0], "Valid until or Expires?") || !strings.Contains(l.Decisions[0], "go with Valid until") {
		t.Errorf("decisions: %v", l.Decisions)
	}
	// without ask there is no question tool
	for _, x := range Tools(Guard{Root: "."}, nil, nil) {
		if x.Def.Name == "question" {
			t.Error("a question tool without anyone to ask")
		}
	}
}

// Compaction keeps the task and the decisions word for word, with the
// model's own brief of the work, and the restored conversation starts
// from it.
func TestCompactionKeepsTheBrief(t *testing.T) {
	root := t.TempDir()
	add := make(chan Added, 1)
	m := &fakeModel{steps: []Response{
		calls("", "t1", "bash", map[string]string{"command": "echo step"}),
		says("- decided: use the v2 API\n- done: step one"), // the brief, asked for by compaction
		says("finished"),
	}}
	m.steps[0].Usage = Usage{In: 1000, CacheRead: 500}
	m.before = func(i int) {
		if i == 0 {
			add <- Added{ID: "a", Text: "use the v2 API, not v1"}
		}
	}
	path := File(t.TempDir(), "c")
	l := &loop{Model: m, ModelID: "m", CompactAt: 1000, Log: &Log{Path: path}, Tools: Tools(Guard{Root: root}, nil, nil)}
	final, err := l.turn(context.Background(), "Migrate the client.", add, nil)
	if err != nil || final != "finished" {
		t.Fatalf("%q %v", final, err)
	}
	ask := m.reqs[1].Messages[len(m.reqs[1].Messages)-1]
	if !strings.Contains(ask.Content[len(ask.Content)-1].Text, "write the brief") {
		t.Errorf("compaction did not ask for the brief: %+v", ask)
	}
	after := m.reqs[2].Messages
	if len(after) != 1 {
		t.Fatalf("after compaction the conversation has %d messages", len(after))
	}
	brief := after[0].Content[0].Text
	for _, want := range []string{"Migrate the client.", "use the v2 API, not v1", "- decided: use the v2 API", "Go on from here."} {
		if !strings.Contains(brief, want) {
			t.Errorf("the brief lacks %q:\n%s", want, brief)
		}
	}
	n := 0
	for _, l := range readLines(t, path) {
		if l.Ev == "compaction" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("compactions: %d", n)
	}
	// restored: the brief, then what came after it
	msgs, task, dec, err := Restore(path)
	if err != nil || task != "Migrate the client." || len(dec) != 1 {
		t.Fatalf("restore: %q %v %v", task, dec, err)
	}
	if len(msgs) != 2 || !strings.HasPrefix(msgs[0].Content[0].Text, "This conversation was compacted") || msgs[1].Content[0].Text != "finished" {
		t.Errorf("restored %+v", msgs)
	}
}

// A conversation comes back from its file as it was, and a turn stopped
// while its tools ran can go on (the calls get a result).
func TestRestore(t *testing.T) {
	root := t.TempDir()
	path := File(t.TempDir(), "c")
	m := &fakeModel{steps: []Response{calls("", "t1", "bash", map[string]string{"command": "echo hi"}), says("hi")}}
	l := &loop{Model: m, ModelID: "m", Log: &Log{Path: path}, Tools: Tools(Guard{Root: root}, nil, nil)}
	if _, err := l.turn(context.Background(), "say hi", nil, nil); err != nil {
		t.Fatal(err)
	}
	msgs, _, _, err := Restore(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(msgs)
	b, _ := json.Marshal(l.Messages)
	if string(a) != string(b) {
		t.Errorf("restored\n%s\nwas\n%s", a, b)
	}
	// stopped mid-call
	_ = (&Log{Path: path}).Write(Line{Ev: "assistant", Calls: []Call{{ID: "t9", Tool: "bash", Args: json.RawMessage(`{"command":"sleep 99"}`)}}, Stop: "tool_use"})
	msgs, _, _, _ = Restore(path)
	last := msgs[len(msgs)-1]
	if last.Role != "user" || last.Content[0].ToolUseID != "t9" || !last.Content[0].IsError {
		t.Errorf("an open call was not closed: %+v", last)
	}
}

func TestAppendUserKeepsResultsFirst(t *testing.T) {
	msgs := appendUser(nil, []Block{{Type: "text", Text: "a"}})
	msgs = appendUser(msgs, []Block{{Type: "tool_result", ToolUseID: "x"}})
	if len(msgs) != 1 || msgs[0].Content[0].Type != "tool_result" {
		t.Errorf("%+v", msgs)
	}
}

// No empty prompt, and an empty answer is not sent back to the model (the
// API refuses empty messages).
func TestLoopEmpty(t *testing.T) {
	l := &loop{Model: &fakeModel{}, ModelID: "m"}
	if _, err := l.turn(context.Background(), "  ", nil, nil); err == nil {
		t.Error("an empty prompt was sent")
	}
	add := make(chan Added, 1)
	m := &fakeModel{steps: []Response{{Message: Message{Role: "assistant"}, StopReason: "end_turn"}, says("ok")}}
	m.before = func(i int) {
		if i == 0 {
			add <- Added{ID: "a", Text: "and?"}
		}
	}
	l = &loop{Model: m, ModelID: "m"}
	if _, err := l.turn(context.Background(), "go", add, nil); err != nil {
		t.Fatal(err)
	}
	for _, msg := range m.reqs[1].Messages {
		if len(msg.Content) == 0 {
			t.Errorf("an empty message was sent: %+v", m.reqs[1].Messages)
		}
	}
	if n := len(m.reqs[1].Messages); n != 1 || len(m.reqs[1].Messages[0].Content) != 2 {
		t.Errorf("the prompt and the added message are not one user message: %+v", m.reqs[1].Messages)
	}
}

// Serial is asked before each tool call and its hold ends right after it.
func TestSerial(t *testing.T) {
	m := &fakeModel{steps: []Response{calls("", "t1", "bash", map[string]string{"command": "echo hi"}), says("hi")}}
	var got []string
	l := &loop{Model: m, ModelID: "m", Tools: Tools(Guard{Root: t.TempDir()}, nil, nil),
		Serial: func(tool string, in json.RawMessage) func() {
			got = append(got, "hold "+tool)
			return func() { got = append(got, "end "+tool) }
		}}
	if _, err := l.turn(context.Background(), "say hi", nil, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "hold bash,end bash" {
		t.Errorf("serial: %v", got)
	}
}

// MaxTurnTokens 0 is no token limit; a set limit still stops the turn.
func TestLoopTokenLimitOnlyWhenSet(t *testing.T) {
	run := func(limit int) error {
		var steps []Response
		for i := 0; i < 3; i++ {
			steps = append(steps, calls("", "t", "bash", map[string]string{"command": "true"}))
		}
		steps = append(steps, says("done"))
		l := &loop{Model: &fakeModel{steps: steps}, ModelID: "m", MaxTurnTokens: limit, Log: &Log{Path: filepath.Join(t.TempDir(), "c.oar.jsonl")}, Tools: Tools(Guard{Root: t.TempDir()}, nil, nil)}
		_, err := l.turn(context.Background(), "go", nil, nil)
		return err
	}
	if err := run(0); err != nil {
		t.Errorf("no limit: %v", err)
	}
	if err := run(250); !errors.Is(err, ErrLimit) {
		t.Errorf("limit 250: %v", err)
	}
}
