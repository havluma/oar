package oar

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A real turn with tools on an OpenAI-compatible endpoint, for a check by
// hand (skipped unless set):
//
//	OAR_LIVE_OPENAI=http://localhost:11434/v1 OAR_LIVE_MODEL=qwen3:8b go test . -run Live -v
//
// OAR_LIVE_TOOLS=json uses the plain JSON protocol from the start.
func TestLiveOpenAITurn(t *testing.T) {
	base, model := os.Getenv("OAR_LIVE_OPENAI"), os.Getenv("OAR_LIVE_MODEL")
	if base == "" || model == "" {
		t.Skip("OAR_LIVE_OPENAI and OAR_LIVE_MODEL not set")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "namn.txt"), []byte("Åsa Öberg\n"), 0o644)
	var m Model = WithToolFallback(&OpenAI{BaseURL: base, Key: os.Getenv("OAR_LIVE_KEY")})
	if os.Getenv("OAR_LIVE_TOOLS") == "json" {
		m = PlainTools{Model: &OpenAI{BaseURL: base, Key: os.Getenv("OAR_LIVE_KEY")}}
	}
	s, err := Open(context.Background(), Config{Dir: dir, Model: model, Provider: "live", Client: m, MaxSteps: 8})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	final, err := s.Turn(ctx, "Read the file namn.txt with the read tool, then answer with the name in it and nothing else.", nil, func(e Event) {
		switch e.Type {
		case EventToolStart:
			t.Logf("tool %s %s", e.Tool, e.Args)
		case EventToolEnd:
			t.Logf("  → %q (error %v)", e.Text, e.IsError)
		}
	})
	t.Logf("answer: %q, usage %+v", final, s.Usage())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(final, "Åsa") {
		t.Errorf("the name did not come back: %q", final)
	}
}
