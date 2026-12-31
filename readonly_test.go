package oar

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A read-only agent gets only the tools that look, and the caller's; its
// system prompt names them and nothing that changes.
func TestReadOnlyToolSet(t *testing.T) {
	dir := t.TempDir()
	sea := Tool{Def: ToolDef{Name: "sea", InputSchema: schema(`{"type":"object"}`)},
		Run: func(context.Context, json.RawMessage) (string, error) { return "calm", nil }}
	cfg := Config{Dir: dir, ReadOnly: true, Tools: []Tool{sea}, Ask: func(Question) (string, error) { return "", nil }}
	var names []string
	for _, tl := range configTools(cfg, dir, markStoreOf(cfg)) {
		names = append(names, tl.Def.Name)
	}
	if want := []string{"read", "ls", "grep", "git", "sea"}; !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
	sys := System(cfg, dir)
	for _, never := range []string{"bash", "edit", "write (", "question"} {
		if strings.Contains(sys, never) {
			t.Errorf("the read-only prompt names %q:\n%s", never, sys)
		}
	}
	if !strings.Contains(sys, "read, ls, grep, git, sea") {
		t.Errorf("the prompt does not name its tools:\n%s", sys)
	}
	// and without ReadOnly the oar keeps its own
	cfg.ReadOnly = false
	names = nil
	for _, tl := range configTools(cfg, dir, markStoreOf(cfg)) {
		names = append(names, tl.Def.Name)
	}
	if !slices.Contains(names, "bash") || !slices.Contains(names, "write") {
		t.Errorf("the oar's own tools went: %v", names)
	}
}

func runTool(t *testing.T, tl Tool, in string) (string, error) {
	t.Helper()
	return tl.Run(context.Background(), json.RawMessage(in))
}

// The read-only tools look inside the guard's folders only, never at
// secrets, and their results stay small.
func TestReadOnlyToolsKeepInside(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "sub", "a.txt"), []byte("one otter\ntwo seals\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("KEY=otter-secret\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("otter ", 5000)), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "x.txt"), []byte("otter outside\n"), 0o644)
	tools := map[string]Tool{}
	for _, tl := range configTools(Config{ReadOnly: true}, root, nil) {
		tools[tl.Def.Name] = tl
	}

	if out, err := runTool(t, tools["ls"], `{}`); err != nil || !strings.Contains(out, "sub/") || strings.Contains(out, ".env") {
		t.Errorf("ls: %q %v", out, err)
	}
	if _, err := runTool(t, tools["ls"], `{"path":"`+filepath.ToSlash(outside)+`"}`); err == nil {
		t.Error("ls outside allowed")
	}
	out, err := runTool(t, tools["grep"], `{"pattern":"otter"}`)
	if err != nil || !strings.Contains(out, "sub/a.txt:1: one otter") || strings.Contains(out, "secret") || strings.Contains(out, "outside") {
		t.Errorf("grep: %q %v", out, err)
	}
	if len(out) > ReadOnlyMax+200 {
		t.Errorf("grep gave %d bytes", len(out))
	}
	if _, err := runTool(t, tools["grep"], `{"pattern":"otter","path":"`+filepath.ToSlash(outside)+`"}`); err == nil {
		t.Error("grep outside allowed")
	}
	if _, err := runTool(t, tools["read"], `{"path":"sub"}`); err == nil || strings.Contains(err.Error(), "bash") || !strings.Contains(err.Error(), "use ls") {
		t.Errorf("read a folder: %v", err)
	}
	if _, err := runTool(t, tools["read"], `{"path":".env"}`); err == nil {
		t.Error("read a secret")
	}
	if out, err := runTool(t, tools["read"], `{"path":"big.txt"}`); err != nil || len(out) > ReadOnlyMax+200 || !strings.Contains(out, "[cut") {
		t.Errorf("read big: %d bytes, %v", len(out), err)
	}
}

// git only looks: log, status and diff; never an option that writes a
// file, runs another program or looks outside the repository; status takes
// no lock.
func TestReadOnlyGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "wt")
	git := func(args ...string) {
		c := exec.Command("git", append([]string{"-C", repo}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	_ = os.MkdirAll(repo, 0o755)
	git("init", "-q")
	_ = os.WriteFile(filepath.Join(repo, "f.txt"), []byte("a\n"), 0o644)
	git("add", ".")
	git("commit", "-qm", "the otter's first commit")
	_ = os.WriteFile(filepath.Join(repo, "f.txt"), []byte("b\n"), 0o644)

	tool := gitTool(Guard{Root: root})
	if out, err := runTool(t, tool, `{"command":"log","dir":"wt","args":["--oneline"]}`); err != nil || !strings.Contains(out, "the otter's first commit") {
		t.Errorf("log: %q %v", out, err)
	}
	if out, err := runTool(t, tool, `{"command":"status","dir":"wt","args":["--short"]}`); err != nil || !strings.Contains(out, "f.txt") {
		t.Errorf("status: %q %v", out, err)
	}
	if out, err := runTool(t, tool, `{"command":"diff","dir":"wt"}`); err != nil || !strings.Contains(out, "+b") {
		t.Errorf("diff: %q %v", out, err)
	}
	for _, in := range []string{
		`{"command":"commit","dir":"wt","args":["-am","x"]}`,
		`{"command":"push","dir":"wt"}`,
		`{"command":"diff","dir":"wt","args":["--output=` + filepath.ToSlash(filepath.Join(repo, "out.txt")) + `"]}`,
		`{"command":"diff","dir":"wt","args":["--no-index","/etc/hostname","f.txt"]}`,
		`{"command":"diff","dir":"wt","args":["--ext-diff"]}`,
		`{"command":"log","dir":"wt","args":["-c","x"]}`,
		`{"command":"log","dir":"/"}`,
	} {
		if out, err := runTool(t, tool, in); err == nil {
			t.Errorf("%s ran: %q", in, out)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "out.txt")); err == nil {
		t.Error("a file was written")
	}
	// a tracked secret is not shown by naming it
	_ = os.WriteFile(filepath.Join(repo, ".env"), []byte("KEY=otter-secret\n"), 0o644)
	git("add", "-f", ".env")
	git("commit", "-qm", "oops")
	for _, in := range []string{
		`{"command":"diff","dir":"wt","args":["HEAD~1","--",".env"]}`,
		`{"command":"diff","dir":"wt","args":["HEAD~1:.env","HEAD:.env"]}`,
		`{"command":"log","dir":"wt","args":["-p","--",".env"]}`,
	} {
		if out, err := runTool(t, tool, in); err == nil || strings.Contains(out, "otter-secret") {
			t.Errorf("%s showed a secret: %q %v", in, out, err)
		}
	}

	// a folder that is no repository is not read as part of one above the
	// folders it may look in
	inner := filepath.Join(repo, "inner")
	_ = os.MkdirAll(inner, 0o755)
	if out, err := runTool(t, gitTool(Guard{Root: inner}), `{"command":"log"}`); err == nil || strings.Contains(out, "first commit") {
		t.Errorf("git looked above its folder: %q %v", out, err)
	}

	if got := gitArgs("log", nil); !slices.Contains(got, "20") {
		t.Errorf("log without a count: %v", got)
	}
	if got := gitArgs("log", []string{"-n", "3"}); slices.Contains(got, "20") {
		t.Errorf("log with a count: %v", got)
	}
}
