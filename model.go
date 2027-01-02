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
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Block is one piece of a message, in the Messages API's own shape.
type Block struct {
	Type string `json:"type"` // text, tool_use, tool_result, thinking, redacted_thinking
	Text string `json:"text,omitempty"`
	// thinking: the model's thinking and its signature (sent back as it
	// came); redacted_thinking: Data
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	// Images go with a tool_result (the read tool on a picture); they are
	// sent as its content blocks.
	Images []Image `json:"-"`
}

// Image is a picture as the model gets it: its media type (image/png,
// image/jpeg, image/gif, image/webp) and its bytes, base64; Path is where
// it was read from (the conversation keeps only the path).
type Image struct {
	MediaType, Data, Path string
}

// Message is a user or assistant message.
type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

// ToolDef is a tool as the model sees it.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Request is one call of the model.
type Request struct {
	Model     string
	System    string
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int
	// Thinking is the budget in tokens for the model's thinking (0: none
	// is asked for; Claude 5 and later then think by their own default).
	// Claude 4.6 and later get it as an effort. MaxTokens counts it too.
	Thinking int
}

// Usage is what one call cost in tokens.
type Usage struct {
	In, Out, CacheRead, CacheWrite int
}

// total is every token counted, read and written.
func (u Usage) total() int { return u.In + u.Out + u.CacheRead + u.CacheWrite }

// Response is the model's message.
type Response struct {
	Message    Message
	StopReason string // end_turn, tool_use, max_tokens, ...
	Usage      Usage
}

// Delta is a piece of the answer as it streams: text, a piece of
// thinking (Thinking), or a tool call beginning (Tool set). Restart says
// the answer broke off and begins again: what streamed before is void.
type Delta struct {
	Text     string
	Tool     string
	Thinking string
	Restart  bool
}

// Model is what the oar talks to (Anthropic; tests give a fake).
type Model interface {
	Stream(ctx context.Context, req Request, on func(Delta)) (Response, error)
}

// Anthropic talks to Anthropic's Messages API, each request authorized by
// Auth (an API key from wherever the caller keeps it).
type Anthropic struct {
	Auth    Credentials
	BaseURL string // default https://api.anthropic.com (ANTHROPIC_BASE_URL)
	Client  *http.Client
	// Retries is how often a call that failed before anything streamed
	// (overloaded, rate limited, a server error) is tried again.
	Retries int
	// IdleTimeout and MaxTime override the package's (0: those).
	IdleTimeout, MaxTime time.Duration
	// CacheTTL is how long the cache points (the system prompt and the
	// last message) live: "" the API's default (5 minutes), or "1h".
	CacheTTL string
}

const apiVersion = "2023-06-01"

// retryWait is the first wait before a call is tried again (doubled each
// time).
var retryWait = time.Second

// defaultClient waits at most 10 minutes for the model to begin its
// answer (a connection that hangs does not hold a turn for ever).
var defaultClient = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 10 * time.Minute
	return t
}()}

// claudeVersion finds the version in a model id of today's shape
// (claude-opus-5-6, claude-opus-5, claude-opus-4-5-20251101).
var claudeVersion = regexp.MustCompile(`claude-[a-z]+-(\d+)(?:[-.](\d{1,2}))?(?:\D|$)`)

// thinkingFields are the request fields that make model think with about
// budget tokens. Claude 4.6 and later think adaptively, steered by an
// effort (the level ThinkingBudget made the budget from; minimal is low),
// and 4.7 and later refuse a budget; they also leave the thinking's text
// out unless display asks for it. Older models, and ids of another shape,
// get the budget.
func thinkingFields(model string, budget int) map[string]any {
	major, minor := 0, 0
	if m := claudeVersion.FindStringSubmatch(model); m != nil {
		major, _ = strconv.Atoi(m[1])
		minor, _ = strconv.Atoi(m[2])
	}
	if major < 4 || major == 4 && minor < 6 {
		return map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": budget}}
	}
	effort := "high"
	switch {
	case budget < ThinkingBudget("medium"):
		effort = "low"
	case budget < ThinkingBudget("high"):
		effort = "medium"
	}
	return map[string]any{
		"thinking":      map[string]any{"type": "adaptive", "display": "summarized"},
		"output_config": map[string]any{"effort": effort},
	}
}

// retryable is an HTTP status worth trying again.
func retryable(code int) bool {
	return code == 429 || code == 529 || code >= 500
}

// Stream calls the model and streams its answer to on. An answer that
// breaks off while it streams (the model sends nothing for IdleTimeout,
// the connection drops, the stream reports an error) is asked once more;
// on then gets a Delta with Restart set, as the answer begins again.
func (a *Anthropic) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error) {
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": req.MaxTokens,
		"messages":   cacheLast(req.Messages, a.cacheControl()),
		"stream":     true,
	}
	if req.System != "" {
		body["system"] = []map[string]any{{"type": "text", "text": req.System, "cache_control": a.cacheControl()}}
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	if req.Thinking >= 1024 && req.MaxTokens > req.Thinking {
		for k, v := range thinkingFields(req.Model, req.Thinking) {
			body[k] = v
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Response{}, err
	}
	for again := 0; ; again++ {
		res, streamed, err := a.once(ctx, req.Model, b, on)
		var broke *brokeOff
		if err == nil || !errors.As(err, &broke) {
			return res, err
		}
		if again >= 1 || ctx.Err() != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			trace(ctx, Trace{Ev: "error", Model: req.Model, Err: err.Error()})
			return res, err
		}
		trace(ctx, Trace{Ev: "retry", Err: err.Error(), Wait: retryWait})
		select {
		case <-ctx.Done():
			trace(ctx, Trace{Ev: "error", Model: req.Model, Err: ctx.Err().Error()})
			return Response{}, ctx.Err()
		case <-time.After(retryWait):
		}
		if streamed && on != nil {
			on(Delta{Restart: true})
		}
	}
}

// IdleTimeout and MaxTime are how long an answer may stream without a
// single event (a ping, a piece of text, thinking or a tool call's input)
// and how long one request may take in all.
const (
	IdleTimeout = 90 * time.Second
	MaxTime     = 15 * time.Minute
)

// brokeOff is an answer that broke off while it streamed: worth asking
// once more.
type brokeOff struct{ err error }

func (b *brokeOff) Error() string { return b.err.Error() }
func (b *brokeOff) Unwrap() error { return b.err }

var (
	errIdle    = errors.New("idle")
	errTooLong = errors.New("too long")
)

// once sends the request (tried again while it fails before anything
// streams) and reads its answer; streamed says whether on got anything.
func (a *Anthropic) once(parent context.Context, model string, b []byte, on func(Delta)) (_ Response, streamed bool, _ error) {
	idle, total := a.IdleTimeout, a.MaxTime
	if idle <= 0 {
		idle = IdleTimeout
	}
	if total <= 0 {
		total = MaxTime
	}
	// ctx ends with the caller's, after total, or when the answer is idle
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	limit := time.AfterFunc(total, func() { cancel(errTooLong) })
	defer limit.Stop()
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	hc := a.Client
	if hc == nil {
		hc = defaultClient
	}
	var resp *http.Response
	start := time.Now()
	// why is err said plainly: the caller's end as it is, the timers'
	// causes in words
	why := func(err error) error {
		if parent.Err() != nil {
			return parent.Err()
		}
		switch context.Cause(ctx) {
		case errIdle:
			return &brokeOff{fmt.Errorf("the model sent nothing for %s in the middle of its answer", idle)}
		case errTooLong:
			return fmt.Errorf("the model's answer took longer than %s", total)
		}
		return err
	}
	fail := func(err error) (Response, bool, error) {
		trace(parent, Trace{Ev: "error", Model: model, Took: time.Since(start), Err: err.Error()})
		return Response{}, streamed, err
	}
	for try := 0; ; try++ {
		r, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/messages", bytes.NewReader(b))
		if err != nil {
			return fail(err)
		}
		r.Header.Set("content-type", "application/json")
		r.Header.Set("anthropic-version", apiVersion)
		if a.Auth == nil {
			return fail(ErrNoKey)
		}
		if err := a.Auth.Apply(r); err != nil {
			return fail(err)
		}
		trace(parent, Trace{Ev: "request", Model: model, Bytes: len(b), Try: try})
		start = time.Now()
		resp, err = hc.Do(r)
		status, msg := 0, ""
		if err != nil {
			if ctx.Err() != nil || try >= a.Retries {
				return fail(why(err))
			}
			msg = err.Error()
		} else if resp.StatusCode == 200 {
			trace(parent, Trace{Ev: "headers", Status: 200, Took: time.Since(start)})
			break
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if !retryable(resp.StatusCode) || try >= a.Retries {
				return fail(fmt.Errorf("the model answered %d: %s", resp.StatusCode, apiError(body)))
			}
			status, msg = resp.StatusCode, apiError(body)
		}
		wait := time.Duration(1<<try) * retryWait
		trace(parent, Trace{Ev: "retry", Try: try, Status: status, Err: msg, Wait: wait})
		select {
		case <-ctx.Done():
			return fail(why(ctx.Err()))
		case <-time.After(wait):
		}
	}
	defer resp.Body.Close()
	// every event is life (a ping, text, thinking, a tool call's input):
	// it starts the idle time again, and a follower sees the first piece
	// and then (at most once a second) that more came
	watch := time.AfterFunc(idle, func() { cancel(errIdle) })
	defer watch.Stop()
	var first, last time.Time
	alive := func(answer bool) {
		watch.Reset(idle)
		now := time.Now()
		switch {
		case first.IsZero():
			if answer {
				first, last = now, now
				trace(parent, Trace{Ev: "first", Took: now.Sub(start)})
			}
		case now.Sub(last) >= time.Second:
			last = now
			trace(parent, Trace{Ev: "progress"})
		}
	}
	res, err := readSSE(resp.Body, func(d Delta) {
		streamed = true
		if on != nil {
			on(d)
		}
	}, alive)
	if err != nil {
		err = why(err)
		if parent.Err() == nil && context.Cause(ctx) == nil {
			err = &brokeOff{err} // the connection dropped, the stream failed
		}
		var broke *brokeOff
		if errors.As(err, &broke) {
			return res, streamed, err // the caller asks again, or says it failed
		}
		_, _, err = fail(err)
		return res, streamed, err
	}
	trace(parent, Trace{Ev: "done", Model: model, Took: max(time.Since(start), time.Millisecond), Usage: res.Usage, Stop: res.StopReason})
	return res, streamed, nil
}

// cacheControl is a cache point, with its TTL when one is set.
func (a *Anthropic) cacheControl() map[string]string {
	cc := map[string]string{"type": "ephemeral"}
	if a.CacheTTL != "" {
		cc["ttl"] = a.CacheTTL
	}
	return cc
}

// cacheLast marks the last message and the one before it as cache points, so
// each step pays only for what is new, and after a forget drops the newest
// exchange the previous call's history end is still cached.
func cacheLast(msgs []Message, cc map[string]string) []map[string]any {
	out := make([]map[string]any, len(msgs))
	for i, m := range msgs {
		blocks := make([]map[string]any, 0, len(m.Content))
		for _, b := range m.Content {
			var x map[string]any
			raw, _ := json.Marshal(b)
			_ = json.Unmarshal(raw, &x)
			if b.Type == "thinking" {
				x["thinking"] = b.Thinking // even when empty
			}
			if b.Type == "tool_use" && len(b.Input) == 0 {
				x["input"] = map[string]any{}
			}
			if b.Type == "tool_result" {
				x["content"] = b.Content // even when empty
				if len(b.Images) > 0 {
					parts := []map[string]any{{"type": "text", "text": b.Content}}
					for _, im := range b.Images {
						parts = append(parts, map[string]any{"type": "image", "source": map[string]any{
							"type": "base64", "media_type": im.MediaType, "data": im.Data}})
					}
					x["content"] = parts
				}
			}
			blocks = append(blocks, x)
		}
		if (i == len(msgs)-1 || i == len(msgs)-2) && len(blocks) > 0 {
			for i := len(blocks) - 1; i >= 0; i-- {
				if t, _ := blocks[i]["type"].(string); t != "thinking" && t != "redacted_thinking" {
					blocks[i]["cache_control"] = cc
					break
				}
			}
		}
		out[i] = map[string]any{"role": m.Role, "content": blocks}
	}
	return out
}

func apiError(b []byte) string {
	var e struct {
		Error struct {
			Type, Message string
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		return e.Error.Type + ": " + e.Error.Message
	}
	return strings.TrimSpace(string(b))
}

// readSSE reads the Messages API's event stream into a response; alive
// (if set) hears of every event, answer set when it is a piece of the
// answer (text, thinking, a tool call or its input).
func readSSE(r io.Reader, on func(Delta), alive func(answer bool)) (Response, error) {
	if alive == nil {
		alive = func(bool) {}
	}
	var res Response
	res.Message.Role = "assistant"
	type partial struct {
		block Block
		json  strings.Builder
	}
	var blocks []*partial
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<16), 1<<24)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message struct {
				Usage usageJSON `json:"usage"`
			} `json:"message"`
			ContentBlock Block `json:"content_block"`
			Delta        struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage usageJSON `json:"usage"`
			Error struct {
				Type, Message string
			} `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &ev) != nil {
			alive(false)
			continue
		}
		alive(ev.Type == "content_block_start" || ev.Type == "content_block_delta")
		switch ev.Type {
		case "message_start":
			ev.Message.Usage.add(&res.Usage)
		case "content_block_start":
			for len(blocks) <= ev.Index {
				blocks = append(blocks, &partial{})
			}
			b := ev.ContentBlock
			b.Input = nil
			blocks[ev.Index].block = b
			if b.Type == "tool_use" && on != nil {
				on(Delta{Tool: b.Name})
			}
		case "content_block_delta":
			if ev.Index >= len(blocks) {
				continue
			}
			p := blocks[ev.Index]
			switch ev.Delta.Type {
			case "text_delta":
				p.block.Text += ev.Delta.Text
				if on != nil {
					on(Delta{Text: ev.Delta.Text})
				}
			case "thinking_delta":
				p.block.Thinking += ev.Delta.Thinking
				if on != nil {
					on(Delta{Thinking: ev.Delta.Thinking})
				}
			case "signature_delta":
				p.block.Signature += ev.Delta.Signature
			case "input_json_delta":
				p.json.WriteString(ev.Delta.PartialJSON)
			}
		case "message_delta":
			if ev.Delta.StopReason != "" {
				res.StopReason = ev.Delta.StopReason
			}
			if ev.Usage.Out > 0 {
				res.Usage.Out = ev.Usage.Out
			}
		case "error":
			return res, fmt.Errorf("the model failed: %s: %s", ev.Error.Type, ev.Error.Message)
		case "message_stop":
			for _, p := range blocks {
				b := p.block
				if b.Type == "tool_use" {
					b.Input = json.RawMessage(p.json.String())
					if len(bytes.TrimSpace(b.Input)) == 0 {
						b.Input = json.RawMessage("{}")
					}
				}
				switch b.Type {
				case "text", "tool_use", "thinking", "redacted_thinking":
					res.Message.Content = append(res.Message.Content, b)
				}
			}
			return res, nil
		}
	}
	if err := sc.Err(); err != nil {
		return res, err
	}
	return res, errors.New("the model's answer broke off")
}

type usageJSON struct {
	In         int `json:"input_tokens"`
	Out        int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
}

func (u usageJSON) add(to *Usage) {
	to.In, to.CacheRead, to.CacheWrite = u.In, u.CacheRead, u.CacheWrite
	if u.Out > 0 {
		to.Out = u.Out
	}
}
