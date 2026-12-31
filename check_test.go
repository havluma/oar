package oar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkRun runs one call of a tool "probe" under Check and says whether
// the tool ran and what the model got back.
func checkRun(t *testing.T, check []string) (bool, Block) {
	t.Helper()
	ran := false
	probe := Tool{Def: ToolDef{Name: "probe", Description: "probe"},
		Run: func(context.Context, json.RawMessage) (string, error) { ran = true; return "ran", nil }}
	m := &fakeModel{steps: []Response{calls("", "t1", "probe", map[string]string{"command": "rm -rf x"}), says("ok")}}
	s, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, Tools: []Tool{probe}, Check: check})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "go", nil, nil); err != nil {
		t.Fatal(err)
	}
	return ran, lastResult(t, m, 1)
}

// A check that exits 1 refuses the call: the tool never runs.
func TestCheckRefuses(t *testing.T) {
	t.Setenv("OAR_TEST_CHECK", "1")
	ran, r := checkRun(t, []string{os.Args[0]})
	if ran || !r.IsError || !strings.Contains(r.Content, "refused by check: no rm") {
		t.Errorf("ran %v, result %+v", ran, r)
	}
}

// A check that exits 0 lets the call run.
func TestCheckAllows(t *testing.T) {
	t.Setenv("OAR_TEST_CHECK", "0")
	ran, r := checkRun(t, []string{os.Args[0]})
	if !ran || r.IsError || r.Content != "ran" {
		t.Errorf("ran %v, result %+v", ran, r)
	}
}

// The check program does not get the model keys.
func TestCheckWithoutKeys(t *testing.T) {
	t.Setenv("OAR_TEST_CHECK", "nokey")
	t.Setenv("ANTHROPIC_API_KEY", "sk-x")
	if err := check(context.Background(), []string{os.Args[0]}, t.TempDir(), "probe", json.RawMessage(`{}`), nil); err != nil {
		t.Errorf("check saw a model key: %v", err)
	}
}

// A relative check program is refused at Open: os/exec would resolve it
// against Dir, which the vessel can write, so it could swap its own check.
func TestOpenCheckRelativeRefused(t *testing.T) {
	_, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: &fakeModel{}, Check: []string{"relative-check"}})
	if err == nil || !strings.Contains(err.Error(), "check program must be an absolute path: relative-check") {
		t.Errorf("Open with a relative check: %v", err)
	}
}

// A check program that is not there refuses (fail closed).
func TestCheckMissingFailsClosed(t *testing.T) {
	ran, r := checkRun(t, []string{filepath.Join(t.TempDir(), "no-such-check")})
	if ran || !r.IsError || !strings.Contains(r.Content, "check failed") {
		t.Errorf("ran %v, result %+v", ran, r)
	}
}
