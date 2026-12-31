package oar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// check runs the check program argv (Config.Check) in dir before a tool
// call, its tool, input and dir as JSON on stdin. Exit 0: the call runs;
// anything else refuses it (fail closed). A live tool (live) adds its
// command or script (absolute) and its env lines as "live".
func check(ctx context.Context, argv []string, dir, tool string, input json.RawMessage, live *LiveTool) error {
	var lc map[string]any
	if live != nil {
		var args map[string]json.RawMessage
		json.Unmarshal(input, &args) // bad input: run refuses it
		script, err := filepath.Abs(live.Script)
		if err != nil {
			return fmt.Errorf("check failed: %w", err)
		}
		if live.Script == "" {
			script = ""
		}
		lc = map[string]any{"command": live.Command, "script": script, "env": argEnv(*live, args)}
	}
	in, err := json.Marshal(struct {
		Tool  string          `json:"tool"`
		Input json.RawMessage `json:"input"`
		Dir   string          `json:"dir"`
		Live  map[string]any  `json:"live,omitempty"`
	}{tool, input, dir, lc})
	if err != nil {
		return fmt.Errorf("check failed: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdin, cmd.WaitDelay = dir, bytes.NewReader(in), time.Second
	cmd.Env = withoutKeys(nil) // the check program never gets the model keys
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && ctx.Err() == nil:
		s := strings.TrimSpace(string(out))
		if len(s) > 500 {
			s = s[:500]
		}
		return errors.New("refused by check: " + s)
	}
	return fmt.Errorf("check failed: %w", err)
}
