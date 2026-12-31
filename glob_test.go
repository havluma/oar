package oar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// glob finds files by pattern inside the guard, never in skipped folders
// or secrets.
func TestGlobTool(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"main.go", "cmd/a.go", "cmd/a_test.go", "cmd/x/b.go", "node_modules/m.go", ".env", "docs/oar.md"} {
		p := filepath.Join(dir, f)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("x"), 0o644)
	}
	tool := globTool(Guard{Root: dir})
	run := func(in string) string {
		t.Helper()
		out, err := tool.Run(context.Background(), json.RawMessage(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		return out
	}
	if got := run(`{"pattern":"*.go"}`); got != "cmd/a.go\ncmd/a_test.go\ncmd/x/b.go\nmain.go" {
		t.Errorf("*.go: %q", got)
	}
	if got := run(`{"pattern":"cmd/*_test.go"}`); got != "cmd/a_test.go" {
		t.Errorf("cmd/*_test.go: %q", got)
	}
	if got := run(`{"pattern":"**/*.{md,go}","path":"cmd"}`); !strings.Contains(got, "cmd/x/b.go") || strings.Contains(got, "oar.md") {
		t.Errorf("in cmd: %q", got)
	}
	if got := run(`{"pattern":".env*"}`); got != "(no files match)" {
		t.Errorf("a secret listed: %q", got)
	}
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"pattern":"*","path":"/"}`)); err == nil {
		t.Error("a folder outside was listed")
	}
	if _, err := globRegexp("{a,b"); err == nil {
		t.Error("an open { was taken")
	}
}
