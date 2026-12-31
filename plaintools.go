package oar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

// PlainTools lets a model without native tool calling use the oar's
// tools through a plain JSON protocol: the tools are described in the
// system prompt, the model writes a call as a fenced block
//
//	```tool
//	{"name": "bash", "input": {"command": "go test ./..."}}
//	```
//
// and gets the result back as text. The calls are taken out of its text
// (they never show as text) and run like native ones, under the same
// guards.
type PlainTools struct{ Model Model }

// toolFence opens a tool call in the plain protocol.
const toolFence = "```tool"

// plainProtocol is how the plain protocol is explained to the model.
func plainProtocol(tools []ToolDef) string {
	var b strings.Builder
	b.WriteString("\n\n# Tools\n\nYou have no native tool calling here: call a tool by writing a fenced block that starts with ```tool, " +
		"holding one JSON object with the tool's name and its input, and end your answer right after it:\n\n" +
		"```tool\n{\"name\": \"read\", \"input\": {\"path\": \"README.md\"}}\n```\n\n" +
		"You may write several such blocks in one answer; each is run in order and its result comes back to you in the next message. " +
		"Write no block when you are done. The tools:\n")
	for _, t := range tools {
		fmt.Fprintf(&b, "\n## %s\n%s\nInput (JSON schema): %s\n", t.Name, strings.TrimSpace(t.Description), compactJSON(t.InputSchema))
	}
	return b.String()
}

func compactJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// plainMessages writes earlier tool calls and their results as text, the
// way the plain protocol has them.
func plainMessages(msgs []Message) []Message {
	names := map[string]string{}
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		var blocks []Block
		var text []string
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				text = append(text, b.Text)
			case "tool_use":
				names[b.ID] = b.Name
				in := b.Input
				if len(in) == 0 {
					in = json.RawMessage("{}")
				}
				call, _ := json.Marshal(map[string]any{"name": b.Name, "input": in})
				text = append(text, toolFence+"\n"+string(call)+"\n```")
			case "tool_result":
				head := "Result of " + firstNonEmpty(names[b.ToolUseID], "the tool")
				if b.IsError {
					head += " (failed)"
				}
				c := b.Content
				if len(b.Images) > 0 {
					c += "\n(the picture is not sent to this model: describe what you need in words)"
				}
				text = append(text, head+":\n"+c)
			}
		}
		if len(text) > 0 {
			blocks = []Block{{Type: "text", Text: strings.Join(text, "\n\n")}}
		}
		if len(blocks) > 0 {
			out = append(out, Message{Role: m.Role, Content: blocks})
		}
	}
	return out
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// Stream asks the model with the plain protocol and turns the calls it
// wrote into tool calls.
func (p PlainTools) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error) {
	if len(req.Tools) == 0 {
		return p.Model.Stream(ctx, req, on)
	}
	inner := req
	inner.Tools = nil
	inner.System = req.System + plainProtocol(req.Tools)
	inner.Messages = plainMessages(req.Messages)
	f := &fenceFilter{on: on}
	res, err := p.Model.Stream(ctx, inner, f.add)
	f.flush()
	if err != nil {
		return res, err
	}
	text, _ := split(res.Message)
	if strings.TrimSpace(text) == "" && res.StopReason != "max_tokens" {
		// a small model that only thought: once more, reminded how to go on
		inner.Messages = append(inner.Messages, Message{Role: "user", Content: []Block{{Type: "text",
			Text: "Your answer was empty. Call a tool with a ```tool block, or give your answer."}}})
		used := res.Usage
		f = &fenceFilter{on: on}
		res, err = p.Model.Stream(ctx, inner, f.add)
		f.flush()
		if err != nil {
			return res, err
		}
		res.Usage.In += used.In
		res.Usage.Out += used.Out
		res.Usage.CacheRead += used.CacheRead
		res.Usage.CacheWrite += used.CacheWrite
		text, _ = split(res.Message)
	}
	rest, calls := parsePlainCalls(text, len(req.Messages))
	res.Message.Content = nil
	if strings.TrimSpace(rest) != "" {
		res.Message.Content = append(res.Message.Content, Block{Type: "text", Text: rest})
	}
	res.Message.Content = append(res.Message.Content, calls...)
	if len(calls) > 0 {
		res.StopReason = "tool_use"
	}
	return res, nil
}

// parsePlainCalls takes the ```tool blocks out of text: what is left, and
// the calls (IDs unique in the conversation: n is its length).
func parsePlainCalls(text string, n int) (string, []Block) {
	var rest strings.Builder
	var calls []Block
	for {
		i := strings.Index(text, toolFence)
		if i < 0 {
			rest.WriteString(text)
			break
		}
		rest.WriteString(text[:i])
		body := text[i+len(toolFence):]
		end := strings.Index(body, "```")
		if end < 0 {
			end = len(body)
		}
		raw := strings.TrimSpace(body[:end])
		text = body[min(end+3, len(body)):]
		var c struct {
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			Arguments json.RawMessage `json:"arguments"` // what some models write instead
		}
		if json.Unmarshal([]byte(raw), &c) != nil || c.Name == "" {
			rest.WriteString(toolFence + "\n" + raw + "\n```") // not a call: keep it as it was
			continue
		}
		in := c.Input
		if len(in) == 0 {
			in = c.Arguments
		}
		calls = append(calls, Block{Type: "tool_use", ID: fmt.Sprintf("plain_%d_%d", n, len(calls)+1), Name: c.Name, Input: validArgs(string(in))})
	}
	return strings.TrimSpace(rest.String()), calls
}

// fenceFilter passes the model's text on as it streams, except the tool
// blocks: a block that begins becomes a tool call delta. It never cuts a
// character in two.
type fenceFilter struct {
	on     func(Delta)
	buf    string
	inside bool
}

func (f *fenceFilter) add(d Delta) {
	if f.on == nil {
		return
	}
	if d.Restart { // the answer begins again: so does the filter
		f.buf, f.inside = "", false
	}
	if d.Text == "" {
		f.on(d)
		return
	}
	f.buf += d.Text
	for {
		if f.inside {
			i := strings.Index(f.buf, "```")
			if i < 0 {
				return
			}
			f.buf, f.inside = f.buf[i+3:], false
			continue
		}
		if i := strings.Index(f.buf, toolFence); i >= 0 {
			f.send(f.buf[:i])
			f.buf, f.inside = f.buf[i+len(toolFence):], true
			f.on(Delta{Tool: "tool"})
			continue
		}
		// keep what may be the start of a fence
		keep := 0
		for k := len(toolFence) - 1; k > 0; k-- {
			if strings.HasSuffix(f.buf, toolFence[:k]) {
				keep = k
				break
			}
		}
		cut := len(f.buf) - keep
		// and a character not whole yet
		for cut > 0 {
			i := cut - 1
			for i > 0 && !utf8.RuneStart(f.buf[i]) {
				i--
			}
			if utf8.FullRuneInString(f.buf[i:cut]) {
				break
			}
			cut = i
		}
		f.send(f.buf[:cut])
		f.buf = f.buf[cut:]
		return
	}
}

func (f *fenceFilter) send(s string) {
	if s != "" {
		f.on(Delta{Text: s})
	}
}

func (f *fenceFilter) flush() {
	if f.on != nil && !f.inside {
		f.send(f.buf)
	}
	f.buf = ""
}

// WithToolFallback is m with native tools while the model has them: once
// it answers ErrNoTools, it is asked through the plain protocol
// (PlainTools) from then on.
func WithToolFallback(m Model) Model { return &toolFallback{native: m} }

type toolFallback struct {
	native Model
	mu     sync.Mutex
	plain  bool
}

func (t *toolFallback) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error) {
	t.mu.Lock()
	plain := t.plain
	t.mu.Unlock()
	if !plain {
		res, err := t.native.Stream(ctx, req, on)
		if !errors.Is(err, ErrNoTools) || len(req.Tools) == 0 {
			return res, err
		}
		t.mu.Lock()
		t.plain = true
		t.mu.Unlock()
	}
	return PlainTools{Model: t.native}.Stream(ctx, req, on)
}
