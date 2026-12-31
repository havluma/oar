package oar

import (
	"strings"
	"testing"
	"time"
)

// A command with no timeout is killed at the default, and says so plainly;
// a bigger timeout given lets it run to its end.
func TestBashDefaultTimeoutKills(t *testing.T) {
	old := bashTimeout
	bashTimeout = time.Second
	defer func() { bashTimeout = old }()
	tools := Tools(Guard{Root: t.TempDir()}, nil, nil)
	start := time.Now()
	_, err := run(t, tools, "bash", map[string]any{"command": "sleep 4"})
	if err == nil || !strings.Contains(err.Error(), "[killed after 1s: timeout; pass timeout=N for longer]") || time.Since(start) > 3*time.Second {
		t.Errorf("no timeout: %v after %s", err, time.Since(start))
	}
	if out, err := run(t, tools, "bash", map[string]any{"command": "sleep 1.5; echo done", "timeout": 5}); err != nil || !strings.Contains(out, "done") {
		t.Errorf("timeout=5: %q %v", out, err)
	}
}
