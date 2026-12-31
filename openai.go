package oar

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// OpenAI talks to any OpenAI-compatible chat completions endpoint
// (POST {BaseURL}/chat/completions, streamed): OpenAI itself, OpenRouter,
// Azure OpenAI, LM Studio, Ollama and llama.cpp. Tools are offered the
// native way (function calling); a model that has none answers
// ErrNoTools, and WithToolFallback then speaks the plain JSON protocol
// (PlainTools) with it.
type OpenAI struct {
	// BaseURL ends before /chat/completions, e.g. https://api.openai.com/v1
	// or http://localhost:11434/v1 (Ollama).
	BaseURL string
	// Key is sent as a bearer token; empty: none (a local server).
	Key string
	// Header holds more headers (Azure: api-key; OpenRouter: HTTP-Referer).
	Header map[string]string
	// MaxTokensField is the name of the answer length limit in the request
	// (empty: "max_tokens"; OpenAI's newer models: "max_completion_tokens").
	MaxTokensField string
	Client         *http.Client
	// Retries is how often a call that failed before anything streamed is
	// tried again.
	Retries int
	// Extra are more fields of every request's body, for a server that
	// takes them (Ollama: keep_alive, options); never one the oar sets.
	Extra map[string]any
}

// ErrNoTools: the model has no native tool calling (an Ollama model
// without the tools capability, for one).
var ErrNoTools = errors.New("the model does not support tools")

// chatMessage is a message of the chat completions API.
type chatMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []chatCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type chatCall struct {
	Index    *int   `json:"index,omitempty"` // streamed pieces only
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func strPtr(s string) *string { return &s }

// chatMessages turns the oar's messages into chat completions messages:
// a user message's tool results become tool messages (first, right after
// the assistant's calls), its text one user message after them.
func chatMessages(system string, msgs []Message) []chatMessage {
	var out []chatMessage
	if system != "" {
		out = append(out, chatMessage{Role: "system", Content: strPtr(system)})
	}
	for _, m := range msgs {
		var text []string
		switch m.Role {
		case "assistant":
			cm := chatMessage{Role: "assistant"}
			for _, b := range m.Content {
				switch b.Type {
				case "text":
					text = append(text, b.Text)
				case "tool_use":
					c := chatCall{ID: b.ID, Type: "function"}
					c.Function.Name = b.Name
					c.Function.Arguments = string(b.Input)
					if strings.TrimSpace(c.Function.Arguments) == "" {
						c.Function.Arguments = "{}"
					}
					cm.ToolCalls = append(cm.ToolCalls, c)
				}
			}
			// a string even with calls only: some servers (Ollama) refuse null
			cm.Content = strPtr(strings.Join(text, "\n"))
			out = append(out, cm)
		default:
			for _, b := range m.Content {
				switch b.Type {
				case "tool_result":
					c := b.Content
					if b.IsError {
						c = "Error: " + c
					}
					if len(b.Images) > 0 {
						c += "\n(the picture is not sent on this endpoint: describe what you need in words)"
					}
					out = append(out, chatMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: strPtr(c)})
				case "text":
					text = append(text, b.Text)
				}
			}
			if len(text) > 0 {
				out = append(out, chatMessage{Role: "user", Content: strPtr(strings.Join(text, "\n\n"))})
			}
		}
	}
	return out
}

// Stream calls the model and streams its answer to on.
func (o *OpenAI) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error) {
	field := o.MaxTokensField
	if field == "" {
		field = "max_tokens"
	}
	body := map[string]any{
		"model":          req.Model,
		"messages":       chatMessages(req.System, req.Messages),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if req.MaxTokens > 0 {
		body[field] = req.MaxTokens
	}
	for k, v := range o.Extra {
		if _, ours := body[k]; !ours {
			body[k] = v
		}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.InputSchema}}
		}
		body["tools"] = tools
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Response{}, err
	}
	resp, err := o.post(ctx, "/chat/completions", b)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	return readChatSSE(resp.Body, on)
}

// OpenAIURL is OpenAI's own API, the base URL when none is given.
const OpenAIURL = "https://api.openai.com/v1"

func (o *OpenAI) url(path string) string {
	base := strings.TrimRight(o.BaseURL, "/")
	if base == "" {
		base = OpenAIURL
	}
	return base + path
}

func (o *OpenAI) header(r *http.Request) {
	r.Header.Set("content-type", "application/json")
	if o.Key != "" {
		r.Header.Set("authorization", "Bearer "+o.Key)
	}
	for k, v := range o.Header {
		r.Header.Set(k, v)
	}
}

// post sends a request, trying again what is worth it.
func (o *OpenAI) post(ctx context.Context, path string, b []byte) (*http.Response, error) {
	hc := o.Client
	if hc == nil {
		hc = defaultClient
	}
	for try := 0; ; try++ {
		r, err := http.NewRequestWithContext(ctx, "POST", o.url(path), bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		o.header(r)
		resp, err := hc.Do(r)
		if err != nil {
			if ctx.Err() != nil || try >= o.Retries {
				return nil, err
			}
		} else if resp.StatusCode == 200 {
			return resp, nil
		} else {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			text := chatError(msg)
			if resp.StatusCode == 400 && noToolsError(text) {
				return nil, fmt.Errorf("%w: %s", ErrNoTools, text)
			}
			if !retryable(resp.StatusCode) || try >= o.Retries {
				return nil, fmt.Errorf("the model answered %d: %s", resp.StatusCode, text)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(1<<try) * retryWait):
		}
	}
}

// noToolsError: a server saying the model cannot take tools (Ollama:
// "... does not support tools").
func noToolsError(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "support tools") || strings.Contains(m, "tools are not supported") ||
		strings.Contains(m, "tool use is not supported") || strings.Contains(m, "does not support function")
}

func chatError(b []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && len(e.Error) > 0 {
		var o struct{ Message, Type string }
		if json.Unmarshal(e.Error, &o) == nil && o.Message != "" {
			return strings.TrimSpace(strings.TrimPrefix(o.Type+": "+o.Message, ": "))
		}
		var s string
		if json.Unmarshal(e.Error, &s) == nil && s != "" {
			return s
		}
	}
	return strings.TrimSpace(string(b))
}

// readChatSSE reads a chat completions event stream into a response.
func readChatSSE(r io.Reader, on func(Delta)) (Response, error) {
	var res Response
	res.Message.Role = "assistant"
	var text strings.Builder
	type partial struct {
		id, name string
		args     strings.Builder
	}
	calls := map[int]*partial{}
	finish := ""
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<16), 1<<24)
	done := false
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			done = true
			break
		}
		var ev struct {
			Choices []struct {
				Delta struct {
					Content   string     `json:"content"`
					ToolCalls []chatCall `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
				Details    struct {
					Cached int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		if len(ev.Error) > 0 && string(ev.Error) != "null" {
			return res, fmt.Errorf("the model failed: %s", chatError([]byte(data)))
		}
		if u := ev.Usage; u != nil {
			res.Usage = Usage{In: u.Prompt - u.Details.Cached, CacheRead: u.Details.Cached, Out: u.Completion}
		}
		for _, ch := range ev.Choices {
			if d := ch.Delta.Content; d != "" {
				text.WriteString(d)
				if on != nil {
					on(Delta{Text: d})
				}
			}
			for _, c := range ch.Delta.ToolCalls {
				i := len(calls)
				if c.Index != nil {
					i = *c.Index
				} else if p, ok := calls[i-1]; ok && (c.ID == "" || c.ID == p.id) {
					i-- // more of the last call (a server that sends no index)
				}
				p, ok := calls[i]
				if !ok {
					p = &partial{}
					calls[i] = p
				}
				if c.ID != "" {
					p.id = c.ID
				}
				if c.Function.Name != "" && p.name == "" {
					p.name = c.Function.Name
					if on != nil {
						on(Delta{Tool: p.name})
					}
				}
				p.args.WriteString(c.Function.Arguments)
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return res, err
	}
	if !done && finish == "" {
		return res, errors.New("the model's answer broke off")
	}
	if t := text.String(); t != "" {
		res.Message.Content = append(res.Message.Content, Block{Type: "text", Text: t})
	}
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for n, i := range idx {
		p := calls[i]
		if p.name == "" {
			continue
		}
		id := p.id
		if id == "" {
			id = fmt.Sprintf("call_%d", n+1)
		}
		res.Message.Content = append(res.Message.Content, Block{Type: "tool_use", ID: id, Name: p.name, Input: validArgs(p.args.String())})
	}
	switch {
	case len(calls) > 0:
		res.StopReason = "tool_use" // some servers say "stop" with calls
	case finish == "length":
		res.StopReason = "max_tokens"
	default:
		res.StopReason = "end_turn"
	}
	return res, nil
}

// validArgs is a tool call's arguments as JSON the oar can keep: what a
// (small) model wrote that is no JSON object goes to the tool as
// {"invalid_arguments": "..."}, so the tool refuses it and the model sees why.
func validArgs(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return json.RawMessage("{}")
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &obj) == nil {
		if obj == nil { // null
			return json.RawMessage("{}")
		}
		return json.RawMessage(s)
	}
	b, _ := json.Marshal(map[string]string{"invalid_arguments": s})
	return b
}

// Models lists the models the endpoint offers (GET {BaseURL}/models).
func (o *OpenAI) Models(ctx context.Context) ([]string, error) {
	r, err := http.NewRequestWithContext(ctx, "GET", o.url("/models"), nil)
	if err != nil {
		return nil, err
	}
	o.header(r)
	hc := o.Client
	if hc == nil {
		hc = defaultClient
	}
	resp, err := hc.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the endpoint answered %d: %s", resp.StatusCode, chatError(b))
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("the endpoint's model list: %w", err)
	}
	out := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		out = append(out, m.ID)
	}
	sort.Strings(out)
	return out, nil
}
