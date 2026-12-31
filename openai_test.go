package oar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// chunk is one chat completions stream event.
func chunk(delta map[string]any, finish string) string {
	ch := map[string]any{"index": 0, "delta": delta}
	if finish != "" {
		ch["finish_reason"] = finish
	}
	b, _ := json.Marshal(map[string]any{"choices": []any{ch}})
	return "data: " + string(b) + "\n\n"
}

func toolDelta(index int, id, name, args string) map[string]any {
	c := map[string]any{"index": index, "function": map[string]any{"arguments": args}}
	if id != "" {
		c["id"], c["type"] = id, "function"
		c["function"].(map[string]any)["name"] = name
	}
	return map[string]any{"tool_calls": []any{c}}
}

// The chat completions stream becomes the model's message: text as it
// comes (a character split over two events arrives whole), tool calls
// put together from their pieces, usage, why it stopped.
func TestOpenAIStream(t *testing.T) {
	var body map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, chunk(map[string]any{"role": "assistant", "content": "Jag tittar "}, ""))
		fmt.Fprint(w, chunk(map[string]any{"content": "på 間 🌊 nu."}, ""))
		fmt.Fprint(w, chunk(toolDelta(0, "call_a", "bash", `{"command":`), ""))
		fmt.Fprint(w, chunk(toolDelta(0, "", "", `"ls åäö"}`), ""))
		fmt.Fprint(w, chunk(toolDelta(1, "call_b", "read", `{"path":"x"}`), ""))
		fmt.Fprint(w, chunk(map[string]any{}, "tool_calls"))
		fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":40}}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	o := &OpenAI{BaseURL: srv.URL + "/v1/", Key: "sk-1", MaxTokensField: "max_completion_tokens"}
	var text strings.Builder
	var tools []string
	res, err := o.Stream(context.Background(), Request{Model: "gpt-x", System: "be brief", MaxTokens: 100,
		Messages: []Message{
			{Role: "user", Content: []Block{{Type: "text", Text: "hej"}}},
			{Role: "assistant", Content: []Block{{Type: "tool_use", ID: "t1", Name: "read", Input: json.RawMessage(`{"path":"a"}`)}}},
			{Role: "user", Content: []Block{{Type: "tool_result", ToolUseID: "t1", Content: "nope", IsError: true}, {Type: "text", Text: "also this"}}},
		},
		Tools: []ToolDef{{Name: "bash", Description: "run", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}, func(d Delta) {
		text.WriteString(d.Text)
		if d.Tool != "" {
			tools = append(tools, d.Tool)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer sk-1" || body["model"] != "gpt-x" || body["max_completion_tokens"] != float64(100) || body["max_tokens"] != nil || body["stream"] != true {
		t.Errorf("request %s %v", auth, body)
	}
	msgs, _ := json.Marshal(body["messages"])
	for _, want := range []string{
		// (keys sorted: the body went through a map)
		`{"content":"be brief","role":"system"}`,
		`{"content":"hej","role":"user"}`,
		`{"content":"","role":"assistant","tool_calls":[{"function":{"arguments":"{\"path\":\"a\"}","name":"read"},"id":"t1","type":"function"}]}`,
		`{"content":"Error: nope","role":"tool","tool_call_id":"t1"},{"content":"also this","role":"user"}`,
	} {
		if !strings.Contains(string(msgs), want) {
			t.Errorf("messages lack %s:\n%s", want, msgs)
		}
	}
	if tl, _ := json.Marshal(body["tools"]); !strings.Contains(string(tl), `"function":{"description":"run","name":"bash","parameters":{"type":"object"}}`) {
		t.Errorf("tools %s", tl)
	}
	if text.String() != "Jag tittar på 間 🌊 nu." || strings.Join(tools, ",") != "bash,read" {
		t.Errorf("streamed %q %v", text.String(), tools)
	}
	c := res.Message.Content
	if res.StopReason != "tool_use" || len(c) != 3 || c[0].Text != "Jag tittar på 間 🌊 nu." ||
		c[1].ID != "call_a" || string(c[1].Input) != `{"command":"ls åäö"}` || c[2].Name != "read" {
		t.Errorf("%+v", res)
	}
	if res.Usage != (Usage{In: 60, CacheRead: 40, Out: 20}) {
		t.Errorf("usage %+v", res.Usage)
	}
}

// A model that writes no JSON object as arguments still gives a call the
// oar can keep (its tool refuses it); a stream cut off is an error; a
// length stop is max_tokens.
func TestOpenAIOddAnswers(t *testing.T) {
	answers := []string{
		chunk(toolDelta(0, "c1", "bash", `ls -la`), "tool_calls") + "data: [DONE]\n\n",
		chunk(map[string]any{"content": "half"}, ""),
		chunk(map[string]any{"content": "long"}, "length") + "data: [DONE]\n\n",
		`data: {"error":{"message":"model crashed"}}` + "\n\n",
	}
	var n int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		a := answers[n]
		n++
		mu.Unlock()
		fmt.Fprint(w, a)
	}))
	defer srv.Close()
	o := &OpenAI{BaseURL: srv.URL}
	req := Request{Model: "m", Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "x"}}}}}
	res, err := o.Stream(context.Background(), req, nil)
	if err != nil || string(res.Message.Content[0].Input) != `{"invalid_arguments":"ls -la"}` {
		t.Errorf("%+v %v", res, err)
	}
	if _, err := o.Stream(context.Background(), req, nil); err == nil {
		t.Error("a broken-off answer is no answer")
	}
	if res, err := o.Stream(context.Background(), req, nil); err != nil || res.StopReason != "max_tokens" {
		t.Errorf("%+v %v", res, err)
	}
	if _, err := o.Stream(context.Background(), req, nil); err == nil || !strings.Contains(err.Error(), "model crashed") {
		t.Errorf("%v", err)
	}
}

// A model without native tools (Ollama says so) is asked again through
// the plain JSON protocol, and stays on it; its tool block becomes a call
// and never shows as text.
func TestToolFallbackToPlainJSON(t *testing.T) {
	var bodies []map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		if b["tools"] != nil {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"registry.ollama.ai/library/gemma3:1b does not support tools","type":"api_error"}}`)
			return
		}
		fmt.Fprint(w, chunk(map[string]any{"content": "Jag kör testerna.\n``"}, ""))
		fmt.Fprint(w, chunk(map[string]any{"content": "`tool\n{\"name\": \"bash\", \"input\": {\"command\": \"go test ./...\"}}\n```\n"}, "stop"))
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	m := WithToolFallback(&OpenAI{BaseURL: srv.URL})
	req := Request{Model: "gemma3:1b", System: "sys",
		Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "fix it"}}}},
		Tools:    []ToolDef{{Name: "bash", Description: "Run a command.", InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`)}}}
	var text strings.Builder
	var tools []string
	res, err := m.Stream(context.Background(), req, func(d Delta) {
		text.WriteString(d.Text)
		if d.Tool != "" {
			tools = append(tools, d.Tool)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || !strings.Contains(fmt.Sprint(bodies[1]["messages"]), "```tool") || !strings.Contains(fmt.Sprint(bodies[1]["messages"]), "## bash") {
		t.Errorf("second request %v", bodies)
	}
	if text.String() != "Jag kör testerna.\n\n" || len(tools) != 1 {
		t.Errorf("streamed %q %v", text.String(), tools)
	}
	c := res.Message.Content
	if res.StopReason != "tool_use" || len(c) != 2 || c[0].Text != "Jag kör testerna." || c[1].Name != "bash" || string(c[1].Input) != `{"command": "go test ./..."}` {
		t.Errorf("%+v", res)
	}
	// the next call goes plain at once, the earlier call and its result as text
	req.Messages = append(req.Messages, res.Message, Message{Role: "user", Content: []Block{{Type: "tool_result", ToolUseID: c[1].ID, Content: "ok åäö"}}})
	if _, err := m.Stream(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 3 || bodies[2]["tools"] != nil {
		t.Fatalf("%d requests", len(bodies))
	}
	if msgs := fmt.Sprint(bodies[2]["messages"]); !strings.Contains(msgs, "Result of bash:\nok åäö") || !strings.Contains(msgs, `{"input":{"command":"go test ./..."},"name":"bash"}`) {
		t.Errorf("history %s", msgs)
	}
}

// The fence filter shows all text but the tool blocks, however the
// stream is cut, and never splits a character.
func TestFenceFilter(t *testing.T) {
	answer := "Först 間 åäö.\n```tool\n{\"name\":\"read\",\"input\":{\"path\":\"ö.md\"}}\n```\nSen 🌊 klart. ``inte ett verktyg``"
	want := "Först 間 åäö.\n\nSen 🌊 klart. ``inte ett verktyg``"
	for size := 1; size <= 9; size++ {
		var got strings.Builder
		tools := 0
		f := &fenceFilter{on: func(d Delta) {
			if !utf8.ValidString(d.Text) {
				t.Errorf("size %d: split character %q", size, d.Text)
			}
			if d.Tool != "" {
				tools++
			}
			got.WriteString(d.Text)
		}}
		b := []byte(answer)
		for i := 0; i < len(b); i += size {
			f.add(Delta{Text: string(b[i:min(i+size, len(b))])})
		}
		f.flush()
		if got.String() != want || tools != 1 {
			t.Errorf("size %d: %q (%d tools)", size, got.String(), tools)
		}
	}
	if string(validArgs(" null ")) != "{}" || string(validArgs("[1]")) != `{"invalid_arguments":"[1]"}` {
		t.Error("validArgs")
	}
	rest, calls := parsePlainCalls(answer+"\n```tool\nnot json\n```", 4)
	if len(calls) != 1 || calls[0].ID != "plain_4_1" || string(calls[0].Input) != `{"path":"ö.md"}` || !strings.Contains(rest, "not json") {
		t.Errorf("%q %+v", rest, calls)
	}
}

// A whole turn on an OpenAI-compatible model: the model id stays as it is
// (an Ollama tag with a colon), the tools run under the same guards, and
// every sign comes back as written.
func TestSessionOnOpenAI(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "x.txt")
	var mu sync.Mutex
	step := 0
	var models []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		step++
		s := step
		models = append(models, fmt.Sprint(b["model"]))
		mu.Unlock()
		switch s {
		case 1:
			args, _ := json.Marshal(map[string]string{"path": "hej.md", "content": "åäö 間 🌊\n"})
			fmt.Fprint(w, chunk(toolDelta(0, "c1", "write", string(args)), ""))
			args, _ = json.Marshal(map[string]string{"path": outside, "content": "no"})
			fmt.Fprint(w, chunk(toolDelta(1, "c2", "write", string(args)), "tool_calls"))
		default:
			fmt.Fprint(w, chunk(map[string]any{"content": "DONE: skrev hej.md ⚓"}, "stop"))
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "c.oar.jsonl")
	s, err := Open(context.Background(), Config{Dir: dir, Model: "qwen3:8b", Provider: "local", Client: &OpenAI{BaseURL: srv.URL}, File: file})
	if err != nil {
		t.Fatal(err)
	}
	var results []Event
	final, err := s.Turn(context.Background(), "skriv hej.md", nil, func(e Event) {
		if e.Type == EventToolEnd {
			results = append(results, e)
		}
	})
	if err != nil || final != "DONE: skrev hej.md ⚓" {
		t.Fatalf("%q %v", final, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hej.md")); string(b) != "åäö 間 🌊\n" {
		t.Errorf("hej.md %q", b)
	}
	if _, err := os.Stat(outside); err == nil || len(results) != 2 || results[0].IsError || !results[1].IsError {
		t.Errorf("the guard did not hold: %+v", results)
	}
	if strings.Join(models, ",") != "qwen3:8b,qwen3:8b" {
		t.Errorf("models %v", models)
	}
	if lines := readLines(t, file); lines[0].Model != "qwen3:8b" {
		t.Errorf("start %+v", lines[0])
	}
	// without a client another provider does not start
	if _, err := Open(context.Background(), Config{Dir: dir, Model: "qwen3:8b", Provider: "local"}); err == nil {
		t.Error("started without a client")
	}
	var ns *NotStarted
	if _, err := Ask(context.Background(), Config{Model: "", Provider: "local", Client: &OpenAI{BaseURL: srv.URL}}, "s", "p"); !errors.As(err, &ns) {
		t.Errorf("no model: %v", err)
	}
}

// A small model that answers nothing on the plain protocol (it only
// thought) is asked once more, reminded how to call a tool.
func TestPlainToolsAsksAgainAfterNothing(t *testing.T) {
	f := &fakeModel{steps: []Response{says(""), says("```tool\n{\"name\":\"read\",\"input\":{\"path\":\"namn.txt\"}}\n```")}}
	res, err := PlainTools{Model: f}.Stream(context.Background(), Request{Model: "m",
		Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "läs"}}}},
		Tools:    []ToolDef{{Name: "read", InputSchema: json.RawMessage(`{}`)}}}, nil)
	if err != nil || len(f.reqs) != 2 || res.StopReason != "tool_use" || res.Usage.In != 200 {
		t.Fatalf("%+v %v %d", res, err, len(f.reqs))
	}
	if last := f.reqs[1].Messages[len(f.reqs[1].Messages)-1]; !strings.Contains(last.Content[0].Text, "empty") {
		t.Errorf("%+v", last)
	}
}
