package oar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sse = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":12,"cache_read_input_tokens":3,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I look"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" now."}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu1","name":"bash","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}
`

// The Messages API stream becomes the model's message, its text streamed
// as it comes; an overloaded model is tried again.
func TestAnthropicStream(t *testing.T) {
	var calls atomic.Int32
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(529)
			fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
			return
		}
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k-1" || r.Header.Get("anthropic-version") == "" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, sse)
	}))
	defer srv.Close()
	old := retryWait
	retryWait = time.Millisecond
	defer func() { retryWait = old }()
	a := &Anthropic{Auth: fixedKey("k-1"), BaseURL: srv.URL, Retries: 1}
	var text strings.Builder
	var tools []string
	res, err := a.Stream(context.Background(), Request{Model: "claude-haiku-5-5", System: "be brief", MaxTokens: 100,
		Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}}},
		Tools:    []ToolDef{{Name: "bash", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}, func(d Delta) {
		text.WriteString(d.Text)
		if d.Tool != "" {
			tools = append(tools, d.Tool)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("%d calls (an overloaded model is tried again)", calls.Load())
	}
	if text.String() != "I look now." || len(tools) != 1 {
		t.Errorf("streamed %q %v", text.String(), tools)
	}
	if res.StopReason != "tool_use" || len(res.Message.Content) != 2 || string(res.Message.Content[1].Input) != `{"command":"ls"}` || res.Message.Content[1].ID != "tu1" {
		t.Errorf("response %+v", res)
	}
	if res.Usage != (Usage{In: 12, CacheRead: 3, Out: 20}) {
		t.Errorf("usage %+v", res.Usage)
	}
	if body["model"] != "claude-haiku-5-5" || body["stream"] != true || body["tools"] == nil || body["system"] == nil {
		t.Errorf("body %v", body)
	}
}

func TestAnthropicRefusesWithReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()
	_, err := (&Anthropic{Auth: fixedKey("bad"), BaseURL: srv.URL, Retries: 3}).Stream(context.Background(), Request{Model: "m", MaxTokens: 1}, nil)
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid x-api-key") {
		t.Errorf("err %v", err)
	}
}

func fixedKey(k string) Credentials {
	return Key{From: "test", Header: "x-api-key", Get: func() (string, error) { return k, nil }}
}

// The oar's requests are authorized by credentials from wherever the
// caller keeps them, tried in order; without a source it reads
// ANTHROPIC_API_KEY, never another tool's login file (pi's auth.json can
// hold Claude account tokens).
func TestCredentials(t *testing.T) {
	keyring := map[string]string{}
	ring := Key{From: "keyring anthropic", Header: "x-api-key", Get: func() (string, error) {
		if k, ok := keyring["anthropic"]; ok {
			return k, nil
		}
		return "", errors.New("not in the keyring")
	}}
	env := map[string]string{"ANTHROPIC_API_KEY": " from-env "}
	c := First(ring, EnvKey("ANTHROPIC_API_KEY", func(k string) string { return env[k] }))
	req, _ := http.NewRequest("POST", "http://x/", nil)
	if err := c.Apply(req); err != nil || req.Header.Get("x-api-key") != "from-env" || Which(c) != "ANTHROPIC_API_KEY" {
		t.Errorf("env: %v %q %q", err, req.Header.Get("x-api-key"), Which(c))
	}
	keyring["anthropic"] = "from-ring"
	if err := c.Apply(req); err != nil || req.Header.Get("x-api-key") != "from-ring" || Which(c) != "keyring anthropic" {
		t.Errorf("keyring first: %v %q", err, req.Header.Get("x-api-key"))
	}
	delete(keyring, "anthropic")
	delete(env, "ANTHROPIC_API_KEY")
	if err := c.Apply(req); !errors.Is(err, ErrNoCredentials) || strings.Contains(err.Error(), "from-") || Which(c) != "" {
		t.Errorf("none: %v", err)
	}
	if c.Name() != "keyring anthropic, then ANTHROPIC_API_KEY" {
		t.Errorf("name %q", c.Name())
	}
	b := Key{From: "B", Header: "authorization", Get: func() (string, error) { return "sk", nil }}
	if b.Apply(req) != nil || req.Header.Get("authorization") != "Bearer sk" {
		t.Errorf("bearer %q", req.Header.Get("authorization"))
	}

	// the oar without credentials of its own: ANTHROPIC_API_KEY of its
	// environment; pi's auth.json is never read
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"anthropic":{"type":"api_key","key":"stored"}}`), 0o600)
	_, err := client(context.Background(), Config{Env: []string{"PI_CODING_AGENT_DIR=" + dir}})
	if !errors.Is(err, ErrNoKey) {
		t.Errorf("read pi's login file: %v", err)
	}
	m, err := client(context.Background(), Config{Env: []string{"ANTHROPIC_API_KEY=k"}})
	if a, ok := m.(*Anthropic); err != nil || !ok || Which(a.Auth) != "ANTHROPIC_API_KEY" {
		t.Errorf("%v %v", m, err)
	}
	if _, err := client(context.Background(), Config{Auth: First(ring)}); !errors.Is(err, ErrNoKey) || !strings.Contains(err.Error(), "keyring anthropic") {
		t.Errorf("%v", err)
	}
}

func TestModelID(t *testing.T) {
	for in, want := range map[string]string{"": DefaultModel, "claude-haiku-5-5": "claude-haiku-5-5", "anthropic/claude-opus-5": "claude-opus-5", "claude-sonnet-5:high": "claude-sonnet-5"} {
		if got, err := ModelID(in); err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
	if _, err := ModelID("openai/gpt-6"); err == nil {
		t.Error("another provider taken")
	}
}

// The public API: Open a session in a folder, Turn, go on in a second
// turn from the conversation file; Ask once with no tools.
func TestSession(t *testing.T) {
	m := &fakeModel{steps: []Response{calls("", "t1", "write", map[string]string{"path": "out.txt", "content": "x"}), says("wrote it")}}
	root, conv := t.TempDir(), t.TempDir()
	guide := filepath.Join(conv, "guide.md")
	_ = os.WriteFile(guide, []byte("# You are a helper"), 0o644)
	cfg := Config{Dir: root, Model: "anthropic/claude-haiku-5-5:high", Guide: guide, File: File(conv, "chore-x"), Client: m}
	s, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var ev events
	final, err := s.Turn(context.Background(), "write out.txt", nil, ev.add)
	if err != nil || final != "wrote it" {
		t.Fatalf("%q %v", final, err)
	}
	if _, err := os.Stat(filepath.Join(root, "out.txt")); err != nil {
		t.Error("the tool did not write")
	}
	if r := m.reqs[0]; r.Model != "claude-haiku-5-5" || !strings.Contains(r.System, "# You are a helper") || len(r.Tools) != 5 {
		t.Errorf("model %q, system %q, %d tools", r.Model, r.System, len(r.Tools))
	}
	if ev.find(EventToolStart).Tool != "write" || s.Usage().In != 200 || s.Cost() <= 0 {
		t.Errorf("events %s, usage %+v", ev.kinds(), s.Usage())
	}
	if l := readLines(t, cfg.File); l[0].Ev != "start" || l[0].Model != "claude-haiku-5-5" || l[0].Dir != root {
		t.Errorf("first line %+v", l[0])
	}
	// a new session goes on from the file
	m.steps = append(m.steps, says("again"))
	s, err = Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "and now?", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(m.reqs[2].Messages); n != 5 {
		t.Errorf("the second turn sent %d messages", n)
	}
	// Ask: one answer, no tools, no conversation
	m.reqs = nil
	m.steps = []Response{says(`{"ideas":[]}`)}
	got, err := Ask(context.Background(), Config{Model: "claude-haiku-5-5", Client: m}, "You suggest ideas", "ideas?")
	if err != nil || got != `{"ideas":[]}` || len(m.reqs[0].Tools) != 0 || m.reqs[0].System != "You suggest ideas" {
		t.Errorf("ask %q %v %+v", got, err, m.reqs)
	}
	// it does not start without a folder, a key, or with another provider
	for name, c := range map[string]Config{
		"no folder":      {Client: m},
		"no key":         {Dir: root, Env: []string{"PI_CODING_AGENT_DIR=" + t.TempDir()}},
		"other provider": {Dir: root, Model: "openai/gpt-6", Client: m},
	} {
		if _, err := Open(context.Background(), c); err == nil {
			t.Errorf("%s: it started", name)
		}
	}
}

// The oar stands on its own: no file of it imports the program it lives
// in, so it can move to a repo of its own as it is.
func TestImportsNothingOfMaren(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if bad := marenImports(t, f); len(bad) > 0 {
			t.Errorf("%s imports maren: %v", f, bad)
		}
	}
}

// marenImports gives the imports of file f that have a path element
// "maren" (whoever hosts it), so the check names no repo.
func marenImports(t *testing.T, f string) []string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	var bad []string
	for _, imp := range parsed.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		for _, el := range strings.Split(p, "/") {
			if el == "maren" {
				bad = append(bad, p)
				break
			}
		}
	}
	return bad
}

// The tools' commands never see a model API key.
func TestToolsDoNotSeeTheKey(t *testing.T) {
	got := withoutKeys([]string{"PATH=/bin", "ANTHROPIC_API_KEY=sk-x", "anthropic_api_key=sk-y", "OPENAI_API_KEY=o", "HOME=/h"})
	if strings.Join(got, " ") != "PATH=/bin HOME=/h" {
		t.Errorf("env: %v", got)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-from-process")
	for _, kv := range withoutKeys(nil) {
		if strings.Contains(kv, "sk-from-process") {
			t.Error("the process's key reached the tools")
		}
	}
}

// CacheTTL puts its ttl on both cache points (system and the last
// message); without it they carry none.
func TestAnthropicCacheTTL(t *testing.T) {
	for _, ttl := range []string{"", "1h"} {
		var body struct {
			System   []map[string]any `json:"system"`
			Messages []struct {
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("content-type", "text/event-stream")
			fmt.Fprint(w, sse)
		}))
		a := &Anthropic{Auth: fixedKey("k-1"), BaseURL: srv.URL, CacheTTL: ttl}
		_, err := a.Stream(context.Background(), Request{Model: "m", System: "s", MaxTokens: 100,
			Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}},
				{Role: "assistant", Content: []Block{{Type: "text", Text: "yo"}}},
				{Role: "user", Content: []Block{{Type: "text", Text: "more"}}}}}, nil)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		sys := body.System[0]["cache_control"].(map[string]any)
		last := body.Messages[2].Content[0]["cache_control"].(map[string]any)
		if body.Messages[0].Content[0]["cache_control"] != nil {
			t.Error("the first message is a cache point")
		}
		if prev, _ := body.Messages[1].Content[0]["cache_control"].(map[string]any); prev["type"] != "ephemeral" || prev["ttl"] != last["ttl"] {
			t.Errorf("ttl %q: message before the last has %v", ttl, prev)
		}
		got1, _ := sys["ttl"].(string)
		got2, _ := last["ttl"].(string)
		if got1 != ttl || got2 != ttl || sys["type"] != "ephemeral" || last["type"] != "ephemeral" {
			t.Errorf("ttl %q: system %v, last %v", ttl, sys, last)
		}
	}
}

// A cache point never lands on a thinking block (the API answers 400
// "thinking.cache_control: Extra inputs are not permitted"): when the last
// message ends with thinking, the block before it carries the marker.
func TestCacheControlSkipsTrailingThinking(t *testing.T) {
	cc := map[string]string{"type": "ephemeral"}
	out := cacheLast([]Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}},
		{Role: "assistant", Content: []Block{{Type: "text", Text: "yo"},
			{Type: "tool_use", ID: "t1", Name: "bash", Input: json.RawMessage(`{}`)},
			{Type: "thinking", Thinking: "hm", Signature: "sig"}}}}, cc)
	blocks := out[1]["content"].([]map[string]any)
	for i, b := range blocks {
		if t2, _ := b["type"].(string); (t2 == "thinking" || t2 == "redacted_thinking") && b["cache_control"] != nil {
			t.Errorf("block %d (%s) carries cache_control", i, t2)
		}
	}
	if blocks[1]["cache_control"] == nil {
		t.Error("the tool_use block before the thinking carries no cache_control")
	}
	if blocks[0]["cache_control"] != nil {
		t.Error("the first text block is a cache point too")
	}
}

// Config.CacheTTL reaches the Anthropic client that client() makes.
func TestClientCacheTTL(t *testing.T) {
	m, err := client(context.Background(), Config{Auth: fixedKey("k-1"), CacheTTL: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := m.(*Anthropic); !ok || a.CacheTTL != "1h" {
		t.Errorf("client: %#v", m)
	}
}
