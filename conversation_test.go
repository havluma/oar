package oar

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a long-running conversation needs of the oar: thinking, pictures, a
// checkpoint compaction that keeps the latest turns.

const thinkingSSE = `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Ada asks about "}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"the tide."}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"High tide at six."}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}

data: {"type":"message_stop"}

`

// The model's thinking streams apart from its answer, comes back with its
// signature, and is sent again as it came.
func TestAnthropicThinking(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, thinkingSSE)
	}))
	defer srv.Close()
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL}
	var thought, text strings.Builder
	prev := Message{Role: "assistant", Content: []Block{{Type: "thinking", Thinking: "", Signature: "s0"}, {Type: "text", Text: "ok"}}}
	res, err := a.Stream(context.Background(), Request{Model: "m", MaxTokens: 16000 + 8192, Thinking: 8192,
		Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}}, prev, {Role: "user", Content: []Block{{Type: "text", Text: "tide?"}}}}},
		func(d Delta) { thought.WriteString(d.Thinking); text.WriteString(d.Text) })
	if err != nil {
		t.Fatal(err)
	}
	if thought.String() != "Ada asks about the tide." || text.String() != "High tide at six." {
		t.Errorf("streamed %q / %q", thought.String(), text.String())
	}
	c := res.Message.Content
	if len(c) != 3 || c[0].Type != "thinking" || c[0].Signature != "sig-1" || c[0].Thinking != "Ada asks about the tide." || c[1].Type != "redacted_thinking" || c[1].Data != "opaque" {
		t.Errorf("content %+v", c)
	}
	th, _ := json.Marshal(body["thinking"])
	if string(th) != `{"budget_tokens":8192,"type":"enabled"}` {
		t.Errorf("thinking %s", th)
	}
	msgs, _ := json.Marshal(body["messages"])
	if !strings.Contains(string(msgs), `{"signature":"s0","thinking":"","type":"thinking"}`) {
		t.Errorf("the earlier thinking was not sent as it came: %s", msgs)
	}
}

func TestThinkingLevels(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		want int
	}{
		{Config{Model: "claude-opus-5:high", Thinking: "model"}, 16384},
		{Config{Model: "claude-opus-5:high"}, 0}, // only when asked
		{Config{Model: "claude-opus-5", Thinking: "medium"}, 8192},
		{Config{Model: "claude-opus-5:off", Thinking: "model"}, 0},
		{Config{Model: "qwen3:8b", Thinking: "model", Provider: "ollama"}, 0},
		{Config{Model: "claude-haiku-5", Thinking: "minimal"}, 1024},
		{Config{Model: "anthropic/claude-x:xhigh", Thinking: "model"}, 16384},
		{Config{Model: "claude-sonnet-5-5", Thinking: "low"}, 2048},
	} {
		if got := thinkingOf(c.cfg); got != c.want {
			t.Errorf("%+v: %d, want %d", c.cfg, got, c.want)
		}
	}
}

// The loop streams the thinking as events and keeps it, with its
// signature, in the conversation: a restored turn sends it again.
func TestLoopKeepsThinking(t *testing.T) {
	root := t.TempDir()
	step := calls("", "t1", "bash", map[string]string{"command": "echo hi"})
	step.Message.Content = append([]Block{{Type: "thinking", Thinking: "I check first.", Signature: "sig"}}, step.Message.Content...)
	m := &fakeModel{steps: []Response{step, says("hi")}}
	path := File(t.TempDir(), "c")
	l := &loop{Model: m, ModelID: "m", Think: 8192, Log: &Log{Path: path}, Tools: Tools(Guard{Root: root}, nil, nil)}
	var ev events
	if _, err := l.turn(context.Background(), "say hi", nil, ev.add); err != nil {
		t.Fatal(err)
	}
	if e := ev.find(EventThinking); e.Text != "I check first." {
		t.Errorf("thinking event %+v (%s)", e, ev.kinds())
	}
	if r := m.reqs[0]; r.Thinking != 8192 || r.MaxTokens != 16000+8192 {
		t.Errorf("request thinking %d, max %d", r.Thinking, r.MaxTokens)
	}
	msgs, _, _, err := Restore(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(msgs)
	b, _ := json.Marshal(l.Messages)
	if string(a) != string(b) || !strings.Contains(string(a), `"signature":"sig"`) {
		t.Errorf("restored\n%s\nwas\n%s", a, b)
	}
}

func writePNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		img.Set(x, 0, color.RGBA{uint8(x), 0, 0, 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// read shows a picture to the model; the conversation keeps its path and
// shows it again when restored.
func TestReadShowsPictures(t *testing.T) {
	root := t.TempDir()
	writePNG(t, filepath.Join(root, "shot.png"), 40, 20)
	m := &fakeModel{steps: []Response{calls("", "t1", "read", map[string]string{"path": "shot.png"}), says("A red line.")}}
	path := File(t.TempDir(), "c")
	l := &loop{Model: m, ModelID: "m", Log: &Log{Path: path}, Tools: Tools(Guard{Root: root}, nil, nil)}
	if _, err := l.turn(context.Background(), "what is in shot.png?", nil, nil); err != nil {
		t.Fatal(err)
	}
	res := m.reqs[1].Messages[len(m.reqs[1].Messages)-1].Content[0]
	if res.Type != "tool_result" || res.IsError || len(res.Images) != 1 || res.Images[0].MediaType != "image/png" || !strings.Contains(res.Content, "40×20") {
		t.Fatalf("result %+v", res)
	}
	sent, _ := json.Marshal(cacheLast(m.reqs[1].Messages, map[string]string{"type": "ephemeral"}))
	if !strings.Contains(string(sent), `"source":{"data":"`+res.Images[0].Data+`","media_type":"image/png","type":"base64"}`) {
		t.Errorf("the picture is not sent: %.300s", sent)
	}
	var lines []Line
	for _, x := range readLines(t, path) {
		if x.Ev == "result" {
			lines = append(lines, x)
		}
	}
	if len(lines) != 1 || len(lines[0].Images) != 1 || lines[0].Images[0] != filepath.Join(root, "shot.png") {
		t.Errorf("result line %+v", lines)
	}
	msgs, _, _, _ := Restore(path)
	if got := msgs[2].Content[0]; len(got.Images) != 1 || got.Images[0].Data != res.Images[0].Data {
		t.Errorf("restored result %+v", got)
	}
	// a text file reads as before; a picture too large on a side is made smaller
	writePNG(t, filepath.Join(root, "wide.png"), 9000, 4)
	im, err := LoadImage(filepath.Join(root, "wide.png"))
	if err != nil || im.MediaType != "image/jpeg" {
		t.Fatalf("wide: %v %s", err, im.MediaType)
	}
	raw, _ := base64.StdEncoding.DecodeString(im.Data)
	if c, _, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil || c.Width != imageSide {
		t.Errorf("shrunk to %+v %v", c, err)
	}
	_ = os.WriteFile(filepath.Join(root, "fake.png"), []byte("not a picture"), 0o644)
	if _, err := LoadImage(filepath.Join(root, "fake.png")); err == nil {
		t.Error("a file that is no picture was shown")
	}
}

// The checkpoint (Config.Checkpoint): between turns the
// conversation becomes a structured checkpoint, the latest turns kept word
// for word; the next one updates it; the file restores the same.
func TestCheckpointCompaction(t *testing.T) {
	root := t.TempDir()
	path := File(t.TempDir(), "conv")
	big := strings.Repeat("x", 4*keepTokens) // a turn too long to keep
	m := &fakeModel{}
	l := &loop{Model: m, ModelID: "m", Checkpoint: true, CompactAt: 1000, Log: &Log{Path: path}, Tools: Tools(Guard{Root: root}, nil, nil)}
	turn := func(prompt string, answers ...Response) {
		t.Helper()
		m.steps = append(m.steps[:len(m.reqs)], answers...)
		if _, err := l.turn(context.Background(), prompt, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	big1 := says("long answer " + big)
	big1.Usage = Usage{In: 500}
	turn("first: "+big, big1)
	small := says("noted")
	small.Usage = Usage{In: 2000} // the context grew past CompactAt
	turn("remember the tide is at six", small)
	// the next turn starts with a checkpoint: asked in pi's format, the
	// small turn kept as it was, then the new prompt
	turn("what did I say?", says("## Goal\n- talk\n## Critical Context\n- tide at six"), says("The tide is at six."))
	ask := m.reqs[2].Messages[len(m.reqs[2].Messages)-1]
	if q := ask.Content[len(ask.Content)-1].Text; !strings.Contains(q, "## Constraints & Preferences") || !strings.Contains(q, "## Critical Context") || strings.Contains(q, "NEW") {
		t.Errorf("checkpoint ask: %s", q)
	}
	after := m.reqs[3].Messages
	if len(after) != 3 || !strings.HasPrefix(after[0].Content[0].Text, CheckpointHead) ||
		after[0].Content[1].Text != "remember the tide is at six" || after[1].Content[0].Text != "noted" ||
		after[2].Content[0].Text != "what did I say?" {
		b, _ := json.MarshalIndent(after, "", " ")
		t.Fatalf("after the checkpoint:\n%.2000s", b)
	}
	restored, _, _, err := Restore(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(restored)
	b, _ := json.Marshal(l.Messages)
	if string(a) != string(b) {
		t.Errorf("restored\n%s\nwas\n%s", a, b)
	}
	// the next compaction updates the checkpoint
	l.context = 5000
	turn("and now?", says("## Goal\n- talk (updated)"), says("Still six."))
	if q := m.reqs[4].Messages[len(m.reqs[4].Messages)-1].Content; !strings.Contains(q[len(q)-1].Text, "NEW") {
		t.Errorf("the second checkpoint was not an update: %+v", q)
	}
	restored, _, _, _ = Restore(path)
	a, _ = json.Marshal(restored)
	b, _ = json.Marshal(l.Messages)
	if string(a) != string(b) {
		t.Errorf("restored after the update\n%s\nwas\n%s", a, b)
	}
}

// During a turn the checkpoint takes all, and the turn's prompt follows it
// word for word.
func TestCheckpointDuringATurn(t *testing.T) {
	root := t.TempDir()
	step := calls("", "t1", "bash", map[string]string{"command": "echo step"})
	step.Usage = Usage{In: 5000}
	m := &fakeModel{steps: []Response{step, says("## Goal\n- the tide"), says("done")}}
	l := &loop{Model: m, ModelID: "m", Checkpoint: true, CompactAt: 1000, Log: &Log{Path: File(t.TempDir(), "h")}, Tools: Tools(Guard{Root: root}, nil, nil)}
	if _, err := l.turn(context.Background(), "Land Goldholm, then tell me.", nil, nil); err != nil {
		t.Fatal(err)
	}
	after := m.reqs[2].Messages
	if len(after) != 1 {
		t.Fatalf("%d messages after", len(after))
	}
	brief := after[0].Content[0].Text
	for _, want := range []string{CheckpointHead, "## Goal\n- the tide", "as it was given:\n\nLand Goldholm, then tell me."} {
		if !strings.Contains(brief, want) {
			t.Errorf("brief lacks %q:\n%s", want, brief)
		}
	}
}

// Seed starts a conversation from another's brief, once.
func TestSeed(t *testing.T) {
	path := File(t.TempDir(), "h")
	if err := Seed(path, "m", "/h", CheckpointHead+"\n\nall of it"); err != nil {
		t.Fatal(err)
	}
	_ = Seed(path, "m", "/h", "again")
	msgs, _, _, err := Restore(path)
	if err != nil || len(msgs) != 1 || !strings.HasSuffix(msgs[0].Content[0].Text, "all of it") {
		t.Errorf("%+v %v", msgs, err)
	}
}

// A picture that says it is huge is refused before it is decoded.
func TestLoadImageRefusesHugePictures(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bomb.png")
	writePNG(t, p, 2, 2)
	b, _ := os.ReadFile(p)
	// IHDR follows the 8-byte signature: length, "IHDR", width, height ...
	binary.BigEndian.PutUint32(b[16:], 100000)
	binary.BigEndian.PutUint32(b[20:], 100000)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	_ = os.WriteFile(p, b, 0o644)
	if _, err := LoadImage(p); err == nil || !strings.Contains(err.Error(), "100000×100000 pixels") {
		t.Errorf("a huge picture: %v", err)
	}
	if _, err := LoadImage(dir); err == nil {
		t.Error("a folder was shown")
	}
}

// A conversation opened from its file knows its size: when it is past
// CompactAt, its next turn starts with the checkpoint (the latest turns
// kept), as a long conversation's turns each run in a process of their own.
func TestCheckpointAfterOpen(t *testing.T) {
	root := t.TempDir()
	file := File(t.TempDir(), "conv")
	m := &fakeModel{}
	open := func() *Session {
		t.Helper()
		s, err := Open(context.Background(), Config{Dir: root, File: file, Client: m, Checkpoint: true, CompactAt: 1000})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	big := says("long " + strings.Repeat("y", 4*keepTokens))
	big.Usage = Usage{In: 300}
	m.steps = []Response{big}
	if _, err := open().Turn(context.Background(), "first", nil, nil); err != nil {
		t.Fatal(err)
	}
	small := says("noted")
	small.Usage = Usage{In: 900, CacheRead: 400}
	m.steps = append(m.steps, small)
	if _, err := open().Turn(context.Background(), "the tide is at six", nil, nil); err != nil {
		t.Fatal(err)
	}
	m.steps = append(m.steps, says("## Goal\n- talk"), says("Six."))
	if _, err := open().Turn(context.Background(), "when is the tide?", nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(m.reqs) != 4 || !strings.Contains(m.reqs[2].Messages[len(m.reqs[2].Messages)-1].Content[0].Text, "## Critical Context") {
		t.Fatalf("no checkpoint before the third turn (%d calls)", len(m.reqs))
	}
	after := m.reqs[3].Messages
	if len(after) != 3 || after[0].Content[1].Text != "the tide is at six" || after[2].Content[0].Text != "when is the tide?" {
		b, _ := json.Marshal(after)
		t.Errorf("after: %.600s", b)
	}
}

// Anchors: every compaction keeps them word for word, before the summary;
// a summary that repeats them loses the copy; more than AnchorsMax is cut.
func TestCheckpointKeepsAnchors(t *testing.T) {
	dir := t.TempDir()
	anchors := filepath.Join(dir, "ANCHORS.md")
	_ = os.WriteFile(anchors, []byte("- Ada decides names.\n- I speak plainly. 間\n"), 0o644)
	m := &fakeModel{steps: []Response{
		says(anchorsTitle + "\n- Ada decides names.\n\n## Goal\n- talk"),
	}}
	l := &loop{Model: m, ModelID: "m", Checkpoint: true, Anchors: anchors, Log: &Log{Path: File(dir, "h")}}
	l.Messages = []Message{
		{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}},
		{Role: "assistant", Content: []Block{{Type: "text", Text: "hello"}}},
	}
	if err := l.checkpoint(context.Background(), nil, 0); err != nil {
		t.Fatal(err)
	}
	brief := l.Messages[0].Content[0].Text
	want := CheckpointHead + "\n\n" + anchorsTitle + "\n- Ada decides names.\n- I speak plainly. 間\n\n## Goal\n- talk"
	if brief != want {
		t.Errorf("brief:\n%s\nwant:\n%s", brief, want)
	}
	ask := m.reqs[0].Messages[len(m.reqs[0].Messages)-1].Content
	if !strings.Contains(ask[len(ask)-1].Text, "do not repeat them") {
		t.Errorf("the ask does not say the anchors are kept")
	}
	// the next one keeps them as they are now (the file changed)
	_ = os.WriteFile(anchors, []byte("- Ada decides names and dates."), 0o644)
	m.steps = append(m.steps, says("## Goal\n- talk more"))
	l.Messages = append(l.Messages, Message{Role: "assistant", Content: []Block{{Type: "text", Text: "ok"}}})
	if err := l.checkpoint(context.Background(), nil, 0); err != nil {
		t.Fatal(err)
	}
	if b := l.Messages[0].Content[0].Text; !strings.Contains(b, anchorsTitle+"\n- Ada decides names and dates.\n\n## Goal\n- talk more") || strings.Count(b, anchorsTitle) != 1 {
		t.Errorf("second brief:\n%s", b)
	}
	// too long: cut whole at the limit, and said
	_ = os.WriteFile(anchors, []byte(strings.Repeat("間", AnchorsMax)), 0o644)
	text, cut := Anchors(anchors)
	if !cut || len(text) > AnchorsMax || !utf8Valid(text) || !strings.Contains(AnchorsBlock(anchors), "past their limit") {
		t.Errorf("cut %v, %d bytes", cut, len(text))
	}
	if AnchorsBlock(filepath.Join(dir, "none.md")) != "" || AnchorsBlock("") != "" {
		t.Error("anchors without a file")
	}
}

func utf8Valid(s string) bool { return !strings.ContainsRune(s, '\uFFFD') }

// A rest (Session.Compact) keeps only a small tail word for word
// (restKeepTokens); an automatic compaction keeps up to keepTokens.
func TestRestKeepsSmallTail(t *testing.T) {
	kept := func(rest bool) int {
		m := &fakeModel{steps: []Response{says("## Goal\n- talk")}}
		l := &loop{Model: m, ModelID: "m", Checkpoint: true, Log: &Log{Path: File(t.TempDir(), "h")}}
		for i := 0; i < 60; i++ {
			l.Messages = append(l.Messages,
				Message{Role: "user", Content: []Block{{Type: "text", Text: strings.Repeat("q", 1600)}}},
				Message{Role: "assistant", Content: []Block{{Type: "text", Text: strings.Repeat("a", 1600)}}})
		}
		var err error
		if rest {
			err = (&Session{l: l}).Compact(context.Background())
		} else {
			err = l.compact(context.Background(), nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, msg := range l.Messages[1:] {
			n += estimate(msg)
		}
		return n
	}
	if r := kept(true); r == 0 || r > restKeepTokens {
		t.Errorf("rest kept %d tokens, want 1..%d", r, restKeepTokens)
	}
	if a := kept(false); a <= restKeepTokens || a > keepTokens {
		t.Errorf("auto kept %d tokens, want %d..%d", a, restKeepTokens, keepTokens)
	}
}
