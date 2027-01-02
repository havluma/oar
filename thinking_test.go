package oar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The request asks for thinking the way its model takes it: adaptive with
// an effort from Claude 4.6 on, a token budget before, nothing when off.
func TestThinkingRequest(t *testing.T) {
	var body map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, thinkingSSE)
	}))
	defer srv.Close()
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL}
	const adaptive = `{"display":"summarized","type":"adaptive"}`
	for _, c := range []struct {
		model, level, thinking, output string
	}{
		{"claude-opus-5-6", "high", adaptive, `{"effort":"high"}`},
		{"claude-sonnet-5-6", "medium", adaptive, `{"effort":"medium"}`},
		{"claude-haiku-5-5", "low", adaptive, `{"effort":"low"}`},
		{"claude-opus-5", "minimal", adaptive, `{"effort":"low"}`},
		{"claude-opus-4-7", "high", adaptive, `{"effort":"high"}`},
		{"claude-sonnet-4-6", "high", adaptive, `{"effort":"high"}`},
		{"claude-haiku-4-5", "medium", `{"budget_tokens":8192,"type":"enabled"}`, ""},
		{"claude-opus-4-5-20251101", "high", `{"budget_tokens":16384,"type":"enabled"}`, ""},
		{"claude-sonnet-4-20250514", "low", `{"budget_tokens":2048,"type":"enabled"}`, ""},
		{"claude-opus-5-6", "off", "", ""},
		{"claude-haiku-4-5", "off", "", ""},
	} {
		t.Run(c.model+" "+c.level, func(t *testing.T) {
			n := ThinkingBudget(c.level)
			_, err := a.Stream(context.Background(), Request{Model: c.model, MaxTokens: 16000 + n, Thinking: n,
				Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(body["thinking"]); got != c.thinking {
				t.Errorf("thinking %s, want %s", got, c.thinking)
			}
			if got := string(body["output_config"]); got != c.output {
				t.Errorf("output_config %s, want %s", got, c.output)
			}
		})
	}
}
