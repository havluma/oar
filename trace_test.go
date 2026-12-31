package oar

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tracer collects a turn's steps (WithTrace).
type tracer struct {
	mu  sync.Mutex
	all []Trace
}

func (r *tracer) on(t Trace) {
	r.mu.Lock()
	r.all = append(r.all, t)
	r.mu.Unlock()
}

func (r *tracer) evs() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, t := range r.all {
		if t.Ev != "progress" {
			out = append(out, t.Ev)
		}
	}
	return strings.Join(out, " ")
}

// A call's steps reach the trace (#166): the request with its size, a
// retry and why, when the model took it, its first token, and the answer
// whole with its usage; never the key.
func TestAnthropicTrace(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(529)
			fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, sse)
	}))
	defer srv.Close()
	old := retryWait
	retryWait = time.Millisecond
	defer func() { retryWait = old }()
	var tr tracer
	a := &Anthropic{Auth: fixedKey("sk-ant-secret-1"), BaseURL: srv.URL, Retries: 1}
	_, err := a.Stream(WithTrace(context.Background(), tr.on), Request{Model: "claude-opus-5-5", MaxTokens: 100,
		Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := tr.evs(); got != "request retry request headers first done" {
		t.Fatalf("steps %q", got)
	}
	req, retry, done := tr.all[0], tr.all[1], tr.all[len(tr.all)-1]
	if req.Model != "claude-opus-5-5" || req.Bytes < 50 || tr.all[2].Try != 1 {
		t.Errorf("request %+v", req)
	}
	if retry.Status != 529 || !strings.Contains(retry.Err, "Overloaded") || retry.Wait <= 0 {
		t.Errorf("retry %+v", retry)
	}
	if done.Usage.Out != 20 || done.Stop != "tool_use" || done.Took <= 0 {
		t.Errorf("done %+v", done)
	}
	b, _ := json.Marshal(tr.all)
	if strings.Contains(string(b), "sk-ant-secret") || strings.Contains(string(b), `"hi"`) {
		t.Errorf("the trace shows the key or what was said: %s", b)
	}

	// a model that never answers: the call ends with its context, and the
	// trace says it failed
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // so the server sees the caller leave
		<-r.Context().Done()
	}))
	defer hang.Close()
	tr = tracer{}
	ctx, cancel := context.WithTimeout(WithTrace(context.Background(), tr.on), 200*time.Millisecond)
	defer cancel()
	_, err = (&Anthropic{Auth: fixedKey("k"), BaseURL: hang.URL, Retries: 3}).Stream(ctx, Request{Model: "m", MaxTokens: 1}, nil)
	if err == nil || tr.evs() != "request error" {
		t.Errorf("hung: %v, steps %q", err, tr.evs())
	}
}

// A turn's tools and compactions reach the trace, with how long they took.
func TestTurnTrace(t *testing.T) {
	m := &fakeModel{steps: []Response{
		{Message: Message{Role: "assistant", Content: []Block{{Type: "tool_use", ID: "t1", Name: "nothing", Input: json.RawMessage(`{}`)}}}, StopReason: "tool_use"},
		{Message: Message{Role: "assistant", Content: []Block{{Type: "text", Text: "ok"}}}, StopReason: "end_turn"},
	}}
	s, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m})
	if err != nil {
		t.Fatal(err)
	}
	var tr tracer
	if _, err := s.Turn(WithTrace(context.Background(), tr.on), "go", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := tr.evs(); got != "turn tool tool" {
		t.Fatalf("steps %q", got)
	}
	if end := tr.all[2]; end.Tool != "nothing" || end.Took <= 0 || !strings.Contains(end.Err, "no tool") {
		t.Errorf("tool %+v", end)
	}
}
