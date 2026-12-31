package oar

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const helloTool = `---
name: hello
description: Greet someone.
parameters: {"type":"object","properties":{"who":{"type":"string"}},"required":["who"]}
---
echo "hello $ARG_WHO"
`

func toolNames(defs []ToolDef) []string {
	var out []string
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

// lastResult is the tool result the model got with request i.
func lastResult(t *testing.T, m *fakeModel, i int) Block {
	t.Helper()
	msgs := m.reqs[i].Messages
	c := msgs[len(msgs)-1].Content
	if len(c) == 0 || c[0].Type != "tool_result" {
		t.Fatalf("request %d ends with no tool result: %+v", i, msgs[len(msgs)-1])
	}
	return c[0]
}

// A tool file written in one turn is offered at the next, and runs.
func TestLiveToolWrittenMidSession(t *testing.T) {
	root := t.TempDir()
	tools := filepath.Join(t.TempDir(), "tools")
	m := &fakeModel{steps: []Response{
		calls("", "t1", "write", map[string]string{"path": filepath.Join(tools, "hello.md"), "content": helloTool}),
		says("I made a tool."),
		calls("", "t2", "hello", map[string]string{"who": "Åsa"}),
		says("Done."),
	}}
	s, err := Open(context.Background(), Config{Dir: root, WriteDirs: []string{root, tools}, ToolDirs: []string{tools},
		Client: m, File: File(t.TempDir(), "c")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "make a tool", nil, nil); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(toolNames(m.reqs[0].Tools), "hello") || slices.Contains(toolNames(m.reqs[1].Tools), "hello") {
		t.Errorf("the tool was offered in the turn it was written: %v", toolNames(m.reqs[1].Tools))
	}
	if r := lastResult(t, m, 1); r.IsError {
		t.Fatalf("write: %s", r.Content)
	}
	if _, err := s.Turn(context.Background(), "use it", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := toolNames(m.reqs[2].Tools); !slices.Contains(got, "hello") || !slices.Contains(got, "bash") {
		t.Errorf("tools at the next turn: %v", got)
	}
	if r := lastResult(t, m, 3); r.IsError || strings.TrimSpace(r.Content) != "hello Åsa" {
		t.Errorf("the live tool gave %q (error %v)", r.Content, r.IsError)
	}
	if !strings.Contains(m.reqs[0].System, tools) {
		t.Errorf("the system prompt does not say where live tools come from")
	}
}

// A broken file is skipped with one line in the conversation file; a
// built-in name and a name an earlier folder has are refused; the turn
// goes on and the good tool works.
func TestLiveToolsBrokenAndClash(t *testing.T) {
	root, a, b := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(a, "hello.md", helloTool)
	write(a, "broken.md", "no front matter here\n")
	write(a, "nocmd.md", "---\nname: nocmd\ndescription: x\n---\n")
	write(a, "badjson.md", "---\nname: badjson\ndescription: x\nparameters: {\"type\":\n---\necho\n")
	write(a, "bash.md", "---\nname: bash\ndescription: mine\n---\necho mine\n")
	write(a, "notes.txt", "not a tool")
	write(b, "hello.md", strings.Replace(helloTool, "hello $ARG_WHO", "other", 1))
	m := &fakeModel{steps: []Response{
		calls("", "t1", "hello", map[string]string{"who": "you"}),
		calls("", "t2", "bash", map[string]string{"command": "echo built-in"}),
		says("ok"),
	}}
	file := File(t.TempDir(), "c")
	s, err := Open(context.Background(), Config{Dir: root, ToolDirs: []string{a, b}, Client: m, File: file})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "go", nil, nil); err != nil {
		t.Fatal(err)
	}
	names := toolNames(m.reqs[0].Tools)
	if n := slices.Index(names, "bash"); n < 0 || slices.Index(names[n+1:], "bash") >= 0 || slices.Contains(names, "nocmd") || slices.Contains(names, "badjson") {
		t.Errorf("offered: %v", names)
	}
	for _, d := range m.reqs[0].Tools {
		if d.Name == "bash" && d.Description == "mine" {
			t.Errorf("a live tool took bash's place")
		}
	}
	if r := lastResult(t, m, 1); strings.TrimSpace(r.Content) != "hello you" {
		t.Errorf("hello (the first folder's) gave %q", r.Content)
	}
	if r := lastResult(t, m, 2); strings.TrimSpace(r.Content) != "built-in" {
		t.Errorf("bash gave %q", r.Content)
	}
	var skipped []string
	for _, l := range readLines(t, file) {
		if l.Ev == "tools" {
			skipped = append(skipped, l.Text)
		}
	}
	want := []string{"badjson.md", "bash.md: the name bash is taken by a built-in tool", "broken.md", "nocmd.md", filepath.Join(b, "hello.md") + ": the name hello is taken by " + filepath.Join(a, "hello.md")}
	if len(skipped) != len(want) {
		t.Fatalf("skipped lines: %q", skipped)
	}
	for i, w := range want {
		if !strings.Contains(skipped[i], w) {
			t.Errorf("skipped line %d: %q, want it to say %q", i, skipped[i], w)
		}
	}
}

// A live tool is held by the guard as bash is: a secret named in its input
// or its script is refused, and a script beside the file runs with the
// input on stdin.
func TestLiveToolGuardAndScript(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("KEY=x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "show.md"), []byte("---\nname: show\ndescription: Show a file.\nparameters: {\n  \"type\": \"object\",\n  \"properties\": {\"path\": {\"type\": \"string\"}}\n}\ntimeout: 30\n---\ncat \"$ARG_PATH\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "echo.md"), []byte("---\nname: echo_input\ndescription: Echo the input.\nscript: echo.sh\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "echo.sh"), []byte("cat; echo \" n=$ARG_N\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "peek.md"), []byte("---\nname: peek\ndescription: Peek.\nscript: peek.sh\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "peek.sh"), []byte("cat .env\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("A"), 0o644)
	m := &fakeModel{steps: []Response{
		calls("", "t1", "show", map[string]string{"path": ".env"}),
		calls("", "t2", "show", map[string]string{"path": "a.txt"}),
		calls("", "t3", "echo_input", map[string]any{"n": 3}),
		calls("", "t4", "peek", map[string]any{}),
		says("ok"),
	}}
	s, err := Open(context.Background(), Config{Dir: root, ToolDirs: []string{dir}, Client: m})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "go", nil, nil); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(t, m, 1); !r.IsError || !strings.Contains(r.Content, "secrets") {
		t.Errorf("a secret in the input: %q", r.Content)
	}
	if r := lastResult(t, m, 2); r.IsError || r.Content != "A" {
		t.Errorf("show a.txt: %q", r.Content)
	}
	if r := lastResult(t, m, 3); r.IsError || strings.TrimSpace(r.Content) != `{"n":3} n=3` {
		t.Errorf("the script: %q", r.Content)
	}
	if r := lastResult(t, m, 4); !r.IsError || !strings.Contains(r.Content, "secrets") {
		t.Errorf("a secret in the script: %q", r.Content)
	}
}

// Only a session that may run commands gets live tools.
func TestLiveToolsNeedBash(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "hello.md"), []byte(helloTool), 0o644)
	for _, cfg := range []Config{{Only: []string{"read", "grep"}}, {ReadOnly: true}} {
		m := &fakeModel{}
		cfg.Dir, cfg.ToolDirs, cfg.Client = t.TempDir(), []string{dir}, m
		s, err := Open(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Turn(context.Background(), "go", nil, nil); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(toolNames(m.reqs[0].Tools), "hello") || strings.Contains(m.reqs[0].System, "Live tools") {
			t.Errorf("%+v got live tools", cfg.Only)
		}
	}
}

func TestParseLiveTool(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"unknown key": "---\nname: x\ndescription: d\ncolour: blue\n---\necho\n",
		"bad name":    "---\nname: two words\ndescription: d\n---\necho\n",
		"no desc":     "---\nname: x\n---\necho\n",
		"not object":  "---\nname: x\ndescription: d\nparameters: {\"type\":\"string\"}\n---\necho\n",
		"script out":  "---\nname: x\ndescription: d\nscript: ../x.sh\n---\n",
		"no script":   "---\nname: x\ndescription: d\nscript: gone.sh\n---\n",
		"bad timeout": "---\nname: x\ndescription: d\ntimeout: soon\n---\necho\n",
	} {
		p := filepath.Join(dir, "t.md")
		_ = os.WriteFile(p, []byte(text), 0o644)
		if _, err := parseLiveTool(p); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	p := filepath.Join(dir, "ok.md")
	_ = os.WriteFile(p, []byte("\ufeff---\r\nname: ok\r\ndescription: 'fine'\r\n---\r\necho a\r\necho b\r\n"), 0o644)
	lt, err := parseLiveTool(p)
	if err != nil || lt.Name != "ok" || lt.Description != "fine" || lt.Command != "echo a\necho b" || string(lt.Parameters) != `{"type":"object","properties":{}}` {
		t.Errorf("%+v %v", lt, err)
	}
}

// A tool travels: one that names a path of this machine, or an absolute
// script, is skipped; one whose program is not here is skipped (one line,
// not an error); variables are fine.
func TestLiveToolsTravel(t *testing.T) {
	dir := t.TempDir()
	home, _ := os.UserHomeDir()
	files := map[string]string{
		"drive.md":    "---\nname: drive\ndescription: d\n---\ncat C:\\Users\\someone\\notes.txt\n",
		"unixhome.md": "---\nname: unixhome\ndescription: d\n---\nls /home/someone/work\n",
		"myhome.md":   "---\nname: myhome\ndescription: d\n---\nls " + filepath.ToSlash(home) + "/x\n",
		"abs.md":      "---\nname: abs\ndescription: d\nscript: /opt/x.sh\n---\n",
		"inscript.md": "---\nname: inscript\ndescription: d\nscript: in.sh\n---\n",
		"in.sh":       "cat /Users/someone/x\n",
		"missing.md":  "---\nname: missing\ndescription: d\nneeds: no-such-program-oar-test\n---\nno-such-program-oar-test\n",
		"vars.md":     "---\nname: vars\ndescription: d\nneeds: git\n---\nls \"$HOME\" \"$TOOL_DIR/x\" https://example.com/a:b\n",
		"empty.md":    "---\n---\necho\n",
	}
	for n, text := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tools, skipped := LoadLiveTools([]string{dir, filepath.Join(dir, "not-there")}, nil)
	if len(tools) != 1 || tools[0].Name != "vars" {
		t.Errorf("tools: %+v", tools)
	}
	why := map[string]string{}
	for _, s := range skipped {
		why[filepath.Base(s.File)] = s.Why
	}
	for n, want := range map[string]string{
		"drive.md": "a path of this machine", "unixhome.md": "a path of this machine", "myhome.md": "a path of this machine",
		"abs.md": "absolute path", "inscript.md": "a path of this machine", "missing.md": "not on this machine", "empty.md": "no name",
	} {
		if !strings.Contains(why[n], want) {
			t.Errorf("%s: %q, want %q", n, why[n], want)
		}
	}
	if len(skipped) != 7 {
		t.Errorf("skipped (a folder that is not there is no line): %+v", skipped)
	}
}

// The guard reads a script line by line too: a forbidden command on a
// later line is refused.
func TestLiveToolScriptLines(t *testing.T) {
	g := Guard{Root: t.TempDir()}
	if why := scriptCheck(g, "echo hi\nenv\n"); why == "" {
		t.Error("env on the second line ran")
	}
	if why := scriptCheck(g, "# printenv is never used\necho hi\n"); why != "" {
		t.Errorf("a comment refused: %s", why)
	}
}

// A tool file larger than liveMax is skipped.
func TestLiveToolTooLarge(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.md")
	_ = os.WriteFile(p, []byte("---\nname: big\ndescription: d\n---\necho "+strings.Repeat("x", liveMax)), 0o644)
	if _, err := parseLiveTool(p); err == nil || !strings.Contains(err.Error(), "KB") {
		t.Errorf("%v", err)
	}
}
