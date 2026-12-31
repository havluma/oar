package oar

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// The tools hold the caller's lines themselves: a protected home is never
// changed (not by write, not by edit, not by bash) except the allowed
// files and a write folder inside it; secrets files are never read.
func TestGuardHoldsTheLines(t *testing.T) {
	home := t.TempDir() // a program's own home
	work := filepath.Join(home, "chores", "c", "work")
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(filepath.Join(home, "state"), 0o755)
	words := filepath.Join(home, "state", "WORDS.md")
	memory := filepath.Join(home, "state", "memory.md")
	_ = os.WriteFile(words, []byte("⟲ tide\n"), 0o644)
	_ = os.WriteFile(memory, []byte("- Ada\n"), 0o644)
	token := filepath.Join(home, "server-token")
	_ = os.WriteFile(token, []byte("t0ken"), 0o644)
	checkout := t.TempDir()
	_ = os.WriteFile(filepath.Join(checkout, ".env"), []byte("KEY=x"), 0o644)
	_ = os.WriteFile(filepath.Join(checkout, ".env.example"), []byte("KEY="), 0o644)
	_ = os.WriteFile(filepath.Join(checkout, "main.go"), []byte("package main"), 0o644)

	// an agent without a repo: it works in its folder inside the home
	g := Guard{Root: work, Protect: []string{home}, Allow: []string{words}, Secrets: []string{token}}
	tools := Tools(g, os.Environ(), nil)
	if _, err := run(t, tools, "write", map[string]string{"path": "notes.md", "content": "x"}); err != nil {
		t.Errorf("its own work folder: %v", err)
	}
	if _, err := run(t, tools, "write", map[string]string{"path": memory, "content": "gone"}); err == nil {
		t.Error("wrote the program's memory")
	}
	if _, err := run(t, tools, "write", map[string]string{"path": "../chore.toml", "content": "status = 'done'"}); err == nil {
		t.Error("wrote its own state file")
	}
	if _, err := run(t, tools, "edit", map[string]any{"path": words, "edits": []map[string]string{{"oldText": "tide", "newText": "tide: ebb and flow"}}}); err != nil {
		t.Errorf("the allowed WORDS.md: %v", err)
	}
	if _, err := run(t, tools, "read", map[string]string{"path": token}); err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Errorf("read the server token: %v", err)
	}
	if b, _ := os.ReadFile(memory); string(b) != "- Ada\n" {
		t.Errorf("memory changed: %q", b)
	}

	// an agent with a repo: reads the checkout, never its secrets
	g2 := Guard{Root: checkout, Write: []string{work}, Read: []string{home}, Protect: []string{home}, Allow: []string{words}}
	t2 := Tools(g2, os.Environ(), nil)
	if out, err := run(t, t2, "read", map[string]string{"path": "main.go"}); err != nil || out != "package main" {
		t.Errorf("read the checkout: %q %v", out, err)
	}
	if _, err := run(t, t2, "read", map[string]string{"path": ".env.example"}); err != nil {
		t.Errorf(".env.example is no secret: %v", err)
	}
	for _, p := range []string{".env", "~/.ssh/id_ed25519", filepath.Join(home, "..", ".aws", "credentials")} {
		if _, err := run(t, t2, "read", map[string]string{"path": p}); err == nil || !strings.Contains(err.Error(), "secret") && !strings.Contains(err.Error(), "outside") {
			t.Errorf("read %s: %v", p, err)
		}
	}
	if _, err := run(t, t2, "read", map[string]string{"path": ".env"}); err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Errorf("read .env: %v", err)
	}
	if _, err := run(t, t2, "read", map[string]string{"path": memory}); err != nil {
		t.Errorf("reading the home it may read: %v", err)
	}
	if _, err := run(t, t2, "write", map[string]string{"path": memory, "content": "x"}); err == nil {
		t.Error("wrote the program's memory")
	}
	// a write folder that holds the protected home does not open it
	g3 := Guard{Root: filepath.Dir(home), Protect: []string{home}}
	if _, err := g3.Path(memory, true); err == nil || !strings.Contains(err.Error(), "never changed") {
		t.Errorf("a protected file under the write folder: %v", err)
	}
}

// bash refuses what would change the protected home or show a secret;
// reading the home and plain words are fine.
func TestGuardCommand(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "chores", "c", "work")
	_ = os.MkdirAll(work, 0o755)
	words := filepath.Join(home, "state", "WORDS.md")
	g := Guard{Root: work, Protect: []string{home}, Allow: []string{words}, Env: []string{"APP_HOME=" + home}}
	h := filepath.ToSlash(home)
	refused := []string{
		"rm -rf " + h,
		"rm -r -f build",
		"Remove-Item -Recurse -Force C:\\x",
		"rmdir /s /q build",
		"echo done > " + h + "/chores/c/chore.toml",
		"echo x >> ../chore.toml",
		"rm " + h + "/state/memory.md",
		"sed -i s/a/b/ " + h + "/state/memory.md",
		"cp /tmp/x " + h + "/sessions/a.toml",
		"git -C " + h + "/state commit -am x",
		"cat .env",
		"cat ~/.ssh/id_rsa",
		"grep KEY config/.env.local",
		"cat ~/.pi/agent/auth.json",
		"printenv",
		"env",
		"env | grep KEY",
		"echo $ANTHROPIC_API_KEY",
		"printenv GH_TOKEN",
		"export",
		"declare -p",
		"echo gone > $APP_HOME/state/memory.md",
		"rm \"${APP_HOME}/sessions/a.toml\"",
		"FILE=$APP_HOME/state/memory.md; cp /tmp/x $FILE",
		"MEM=" + h + "/state/memory.md touch x",
	}
	for _, c := range refused {
		if why := g.Command(c); why == "" {
			t.Errorf("%q not refused", c)
		}
		// an overseer that may look into the worktrees refuses them too
		look := g
		look.Look = []string{filepath.Join(home, "worktrees")}
		if why := look.Command(c); why == "" {
			t.Errorf("%q not refused when looking", c)
		}
	}
	fine := []string{
		"cat " + h + "/state/memory.md",
		"ls -la " + h + "/chores",
		"echo x > notes.md && cat notes.md",
		"echo ⟲ >> " + filepath.ToSlash(words),
		"go test ./... 2>&1 | tail",
		"git commit -m 'keep secrets out of logs'",
		"cat .env.example",
		"go env GOPATH",
		"env FOO=1 go build ./...",
		"set -e; make",
		"gh pr merge 131 --squash",
		"echo $HOME",
		"echo $monkey",
		"cat $APP_HOME/state/memory.md",
		"export GOFLAGS=-mod=mod",
		"echo $UNSET_VAR/x > out.txt",
	}
	for _, c := range fine {
		if why := g.Command(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	// an agent in a checkout inside the protected home (a clone) runs
	// git there; its words are no paths
	clone := filepath.Join(home, "clones", "shop")
	_ = os.MkdirAll(clone, 0o755)
	gc := Guard{Root: clone, Write: []string{work}, Protect: []string{home}}
	if why := gc.Command("git fetch origin main && git worktree add " + filepath.ToSlash(work) + "/wt origin/main"); why != "" {
		t.Errorf("git in a clone refused: %s", why)
	}
	if why := gc.Command("echo x > README.md"); why == "" {
		t.Error("wrote into the protected clone")
	}
	if runtime.GOOS == "windows" {
		return
	}
	mem := filepath.Join(home, "state", "memory.md")
	_ = os.MkdirAll(filepath.Dir(mem), 0o755)
	_ = os.WriteFile(mem, []byte("keep"), 0o644)
	if _, err := run(t, Tools(g, os.Environ(), nil), "bash", map[string]string{"command": "echo gone > " + mem}); err == nil {
		t.Error("bash wrote into the protected home")
	}
	if b, _ := os.ReadFile(mem); string(b) != "keep" {
		t.Errorf("memory: %q", b)
	}
}

// A turn stops cleanly at its token limit: the results it had go with one
// last request, without running more tools, and the model's words on what
// is done and what is left are its answer (with ErrLimit).
func TestLoopStopsAtTheTokenLimit(t *testing.T) {
	var steps []Response
	for i := 0; i < 3; i++ {
		steps = append(steps, calls("", "t", "bash", map[string]string{"command": "true"}))
	}
	wrap := calls("Done: ran true three times. Left: the tests.", "t9", "write", map[string]string{"path": "late.txt", "content": "x"})
	steps = append(steps, wrap)
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "c.oar.jsonl")
	m := &fakeModel{steps: steps}
	l := &loop{Model: m, ModelID: "m", MaxTurnTokens: 250, Log: &Log{Path: path}, Tools: Tools(Guard{Root: root}, nil, nil)}
	answer, err := l.turn(context.Background(), "go", nil, nil)
	if !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "330 tokens (the limit is 250)") {
		t.Fatalf("err %v", err)
	}
	if answer != "Done: ran true three times. Left: the tests." {
		t.Errorf("answer %q", answer)
	}
	if len(m.reqs) != 4 {
		t.Fatalf("%d requests", len(m.reqs))
	}
	last := m.reqs[3].Messages[len(m.reqs[3].Messages)-1]
	if last.Role != "user" || len(last.Content) != 2 || last.Content[0].Type != "tool_result" || !strings.Contains(last.Content[1].Text, "call no more tools") {
		t.Errorf("the last request: %+v", last)
	}
	if _, err := os.Stat(filepath.Join(root, "late.txt")); err == nil {
		t.Error("a tool ran after the limit")
	}
	if a := l.Messages[len(l.Messages)-1]; a.Role != "assistant" || len(a.Content) != 1 || a.Content[0].Type != "text" {
		t.Errorf("a tool call after the limit was kept: %+v", a)
	}
	lines := readLines(t, path)
	if last := lines[len(lines)-1]; last.Ev != "usage" || lines[len(lines)-2].Stop != "limit" {
		t.Errorf("log ends %+v %+v", lines[len(lines)-2], last)
	}
	// the conversation goes on from its file
	msgs, _, _, err := Restore(path)
	if err != nil || msgs[len(msgs)-1].Role != "assistant" {
		t.Errorf("restore %v", err)
	}
	if Tokens(2_000_000) != "2M" || Tokens(1_500_000) != "1.5M" || Tokens(2_345_678) != "2.35M" || Tokens(450_200) != "450k" || Tokens(812) != "812" {
		t.Error("Tokens")
	}
}

// Every sign is carried: the conversation file keeps text as written (no
// \u003c for <), and a cut never splits a character.
func TestEverySignInTheConversation(t *testing.T) {
	signs := "åäö ÅSA 間 → ⇄ ⟲ 🌊⚓ <b>&amp; \x01 \x1b[0m end"
	path := filepath.Join(t.TempDir(), "c.oar.jsonl")
	l := &loop{Model: &fakeModel{steps: []Response{says(signs)}}, ModelID: "m", Log: &Log{Path: path}}
	if _, err := l.turn(context.Background(), signs, nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "åäö ÅSA 間 → ⇄ ⟲ 🌊⚓ <b>&amp;") || strings.Contains(string(raw), `\u003c`) {
		t.Errorf("not as written:\n%s", raw)
	}
	lines := readLines(t, path)
	got := map[string]string{}
	for _, x := range lines {
		got[x.Ev] = x.Text
	}
	if got["user"] != signs || got["assistant"] != signs {
		t.Errorf("not the same bytes back: %q / %q", got["user"], got["assistant"])
	}
	msgs, _, _, err := Restore(path)
	if err != nil || len(msgs) != 2 || msgs[0].Content[0].Text != signs || msgs[1].Content[0].Text != signs {
		t.Errorf("restored %+v %v", msgs, err)
	}
	// a long output cut at its limit keeps whole characters
	long := strings.Repeat("間", maxBytes)
	if s, _ := head([]string{long}); !utf8.ValidString(s) {
		t.Error("head split a character")
	}
	if s := tail("x" + long); !utf8.ValidString(s) {
		t.Error("tail split a character")
	}
}

// The question tool carries how sure the agent is.
func TestQuestionToolSure(t *testing.T) {
	var got Question
	tools := Tools(Guard{Root: t.TempDir()}, nil, func(q Question) (string, error) { got = q; return "ok", nil })
	if _, err := run(t, tools, "question", map[string]string{"question": "Which config is live?", "why": "deploys read one", "sure": "dont_know"}); err != nil {
		t.Fatal(err)
	}
	if got.Sure != "dont_know" || got.Text != "Which config is live?" {
		t.Errorf("asked %+v", got)
	}
}

// An overseer (Guard.Look) may go into the worktrees it oversees and
// look: cd, read-only git, commands that only read and the commands it
// trusts (Guard.Trusted); it changes nothing there.
func TestGuardLook(t *testing.T) {
	home := t.TempDir()
	own := filepath.Join(home, "overseer")
	wt := filepath.Join(home, "worktrees", "shop", "issue-7")
	for _, d := range []string{own, wt, filepath.Join(home, "sessions")} {
		_ = os.MkdirAll(d, 0o755)
	}
	g := Guard{Root: own, Protect: []string{home}, Look: []string{filepath.Join(home, "worktrees")}, Trusted: []string{"keeper.exe"}}
	w, h := filepath.ToSlash(wt), filepath.ToSlash(home)
	fine := []string{
		"cd " + w + " && git status",
		"cd " + w + "; git log --oneline -5 | head -3",
		"cd " + w + " && git diff main...HEAD --stat && git show HEAD:README.md",
		"git -C " + w + " diff --stat",
		"cd " + w + " && ls -la && cat go.mod && grep -rn TODO . | wc -l",
		"cd " + w + " && git log 2>&1 > /dev/null",
		"cd " + w + " && find . -name '*.go' | sort",
		"cd " + w + " && gh pr view 7 --comments",
		"cd " + w + " && keeper diff",
		"cd " + w + " && keeper.exe diff",
		"cd " + w + " && cd " + filepath.ToSlash(own) + " && echo x > notes.txt",
		"echo x > notes.md",
		"cat " + h + "/sessions/a.toml",
		"cd " + h + "/sessions && ls && git log -3",
		"cd .. && ls && grep -rn x " + h + "/chores",
	}
	for _, c := range fine {
		if why := g.Command(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	refused := []string{
		"cd " + w + " && rm go.sum",
		"cd " + w + " && echo x > notes.md",
		"cd " + w + " && git commit -am x",
		"cd " + w + " && git checkout -- .",
		"cd " + w + " && git diff --output=patch.txt",
		"cd " + w + " && sed -i s/a/b/ go.mod",
		"cd " + w + " && find . -name x -delete",
		"cd " + w + " && npm install",
		"cd " + w + " && other diff",
		"cd " + h + "/sessions && touch a.toml",
		"cd " + w + " && gh pr merge 7",
		"cd " + w + " && bash -c 'rm x'",
		"cd " + w + " && ls | tee out.txt",
		"pushd " + w + " && touch x",
		"git -C " + w + " commit -am x",
		"rm " + w + "/go.sum",
		"echo x > " + w + "/notes.md",
	}
	for _, c := range refused {
		if why := g.Command(c); why == "" {
			t.Errorf("%q not refused", c)
		}
	}
	// the tools: a file there reads, never writes
	_ = os.WriteFile(filepath.Join(wt, "go.mod"), []byte("module shop"), 0o644)
	g.Read = []string{home}
	if _, err := g.Path(filepath.Join(wt, "go.mod"), false); err != nil {
		t.Errorf("read: %v", err)
	}
	if _, err := g.Path(filepath.Join(wt, "go.mod"), true); err == nil {
		t.Error("a worktree file may be written")
	}
}
