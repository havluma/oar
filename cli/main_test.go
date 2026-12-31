package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/havluma/oar"
)

// fakeModel answers each call with the next of its steps, and keeps the
// requests.
type fakeModel struct {
	mu    sync.Mutex
	steps []oar.Response
	reqs  []oar.Request
}

func (f *fakeModel) Stream(_ context.Context, req oar.Request, _ func(oar.Delta)) (oar.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req.Messages = append([]oar.Message(nil), req.Messages...)
	f.reqs = append(f.reqs, req)
	i := len(f.reqs) - 1
	if i >= len(f.steps) {
		return says("done"), nil
	}
	return f.steps[i], nil
}

func says(text string) oar.Response {
	return oar.Response{StopReason: "end_turn", Message: oar.Message{Role: "assistant", Content: []oar.Block{{Type: "text", Text: text}}}}
}

func calls(id, tool string, args any) oar.Response {
	in, _ := json.Marshal(args)
	return oar.Response{StopReason: "tool_use", Message: oar.Message{Role: "assistant", Content: []oar.Block{{Type: "tool_use", ID: id, Name: tool, Input: in}}}}
}

// testApp is the command with its own folder (OAR_HOME), environment and
// streams.
type testApp struct {
	*app
	home     string
	vars     map[string]string
	out, err bytes.Buffer
}

func newApp(t *testing.T, stdin string) *testApp {
	t.Helper()
	ta := &testApp{home: t.TempDir(), vars: map[string]string{}}
	ta.vars["OAR_HOME"] = ta.home
	ta.app = &app{in: strings.NewReader(stdin), env: func(k string) string { return ta.vars[k] }, environ: []string{"PATH=" + os.Getenv("PATH")}, stdinIsTerminal: stdin == ""}
	ta.app.out, ta.app.errOut = &ta.out, &ta.err
	return ta
}

func (ta *testApp) settings(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ta.home, "config.json"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (ta *testApp) login(t *testing.T) {
	t.Helper()
	later := time.Now().Add(time.Hour).UnixMilli()
	s := fmt.Sprintf(`{"anthropic":{"type":"oauth","access":"sk-ant-oat-secret","refresh":"sk-ant-ort-secret","expires":%d}}`, later)
	if err := os.WriteFile(filepath.Join(ta.home, "auth.json"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHelpAndUnknown(t *testing.T) {
	ta := newApp(t, "")
	if code := ta.main(context.Background(), []string{"--help"}); code != 0 || !strings.Contains(ta.out.String(), "oar run") {
		t.Errorf("--help: %d %q", code, ta.out.String())
	}
	ta = newApp(t, "")
	if code := ta.main(context.Background(), []string{"fly"}); code != 2 || !strings.Contains(ta.err.String(), `unknown command "fly"`) {
		t.Errorf("unknown command: %d %q", code, ta.err.String())
	}
	ta = newApp(t, "")
	if code := ta.main(context.Background(), nil); code != 2 {
		t.Errorf("no command: %d", code)
	}
}

func TestParseRun(t *testing.T) {
	ta := newApp(t, "")
	o, err := ta.parseRun([]string{"--model", "claude-haiku-5-5", "--tools", "read,bash", "--yes", "--dir", "x", "-v", "fix", "the", "tests"})
	if err != nil {
		t.Fatal(err)
	}
	if o.model != "claude-haiku-5-5" || o.tools != "read,bash" || !o.yes || o.dir != "x" || !o.verbose || o.prompt != "fix the tests" || o.chat {
		t.Errorf("%+v", o)
	}
	// the prompt from stdin: "-", or piped with no words
	for _, args := range [][]string{{"-"}, {}} {
		ta = newApp(t, "from stdin\n")
		if o, err := ta.parseRun(args); err != nil || o.prompt != "from stdin\n" {
			t.Errorf("%v: %q %v", args, o.prompt, err)
		}
	}
	// no prompt at all, a prompt with --chat, an unknown flag
	ta = newApp(t, "")
	for _, args := range [][]string{{}, {"--chat", "hi"}, {"--nope", "hi"}} {
		if _, err := ta.parseRun(args); err == nil {
			t.Errorf("%v taken", args)
		} else if _, ok := err.(usageError); !ok {
			t.Errorf("%v: not a usage error: %v", args, err)
		}
	}
}

func TestTools(t *testing.T) {
	ta := newApp(t, "")
	cfg, err := ta.config(runOptions{dir: "."}, Settings{})
	if err != nil || strings.Join(cfg.Only, ",") != "read,grep,glob" {
		t.Errorf("default: %v %v", cfg.Only, err)
	}
	cfg, err = ta.config(runOptions{dir: ".", tools: "read, bash ,edit,write", yes: true}, Settings{})
	if err != nil || strings.Join(cfg.Only, ",") != "read,bash,edit,write" {
		t.Errorf("with --yes: %v %v", cfg.Only, err)
	}
	cfg, err = ta.config(runOptions{dir: "."}, Settings{Tools: []string{"glob"}})
	if err != nil || strings.Join(cfg.Only, ",") != "glob" {
		t.Errorf("settings: %v %v", cfg.Only, err)
	}
	// unknown tools are refused, and changing ones without --yes, before
	// the model is asked anything
	for _, c := range []struct{ tools, want string }{
		{"read,shell", `unknown tool "shell"`},
		{"question", `unknown tool "question"`},
		{"read,write", "add --yes"},
		{"bash", "add --yes"},
	} {
		ta := newApp(t, "")
		ta.client = &fakeModel{}
		code := ta.main(context.Background(), []string{"run", "--tools", c.tools, "hi"})
		if code != 2 || !strings.Contains(ta.err.String(), c.want) {
			t.Errorf("%s: %d %q", c.tools, code, ta.err.String())
		}
		if len(ta.client.(*fakeModel).reqs) != 0 {
			t.Errorf("%s: the model was asked", c.tools)
		}
	}
}

// Credentials: an explicit choice (--auth, else the settings') wins;
// without one the key when ANTHROPIC_API_KEY is set, else the login.
func TestAuth(t *testing.T) {
	which := func(ta *testApp, o runOptions, s Settings) string {
		t.Helper()
		o.dir = "."
		cfg, err := ta.config(o, s)
		if err != nil {
			t.Fatal(err)
		}
		return oar.Which(cfg.Auth)
	}
	ta := newApp(t, "")
	ta.login(t)
	login := oar.NewSubscription(oar.AuthFile(ta.env)).Name()
	if w := which(ta, runOptions{}, Settings{}); w != login {
		t.Errorf("login only: %q", w)
	}
	ta.vars["ANTHROPIC_API_KEY"] = "sk-ant-key-secret"
	if w := which(ta, runOptions{}, Settings{}); w != "ANTHROPIC_API_KEY" {
		t.Errorf("key set: %q", w)
	}
	if w := which(ta, runOptions{}, Settings{Auth: "login"}); w != login {
		t.Errorf("settings say login: %q", w)
	}
	if w := which(ta, runOptions{auth: "key"}, Settings{Auth: "login"}); w != "ANTHROPIC_API_KEY" {
		t.Errorf("--auth key over the settings: %q", w)
	}
	if _, err := ta.config(runOptions{dir: ".", auth: "password"}, Settings{}); err == nil {
		t.Error("--auth password taken")
	}
	// status says which one a run uses, never the secret
	ta.out.Reset()
	if code := ta.main(context.Background(), []string{"status"}); code != 0 || !strings.Contains(ta.out.String(), "uses:     ANTHROPIC_API_KEY") || strings.Contains(ta.out.String(), "secret") {
		t.Errorf("status: %d %s", code, ta.out.String())
	}
	// nothing at all: the run says how to get credentials
	ta = newApp(t, "")
	if code := ta.main(context.Background(), []string{"run", "hi"}); code != 1 || !strings.Contains(ta.err.String(), "oar login") {
		t.Errorf("no credentials: %d %q", code, ta.err.String())
	}
}

func TestSettings(t *testing.T) {
	ta := newApp(t, "")
	ta.settings(t, `{"model":"claude-haiku-5-5","auth":"key","max_steps":3,"providers":{"local":{"url":"http://localhost:11434/v1"}}}`)
	s, err := ta.app.settings()
	if err != nil || s.Model != "claude-haiku-5-5" || s.Auth != "key" || s.MaxSteps != 3 || s.Providers["local"].URL == "" {
		t.Errorf("%+v %v", s, err)
	}
	cfg, err := ta.config(runOptions{dir: ".", model: "local/qwen3:8b"}, s)
	if err != nil || cfg.Provider != "local" || cfg.Model != "qwen3:8b" || cfg.Client == nil || cfg.MaxSteps != 3 {
		t.Errorf("provider: %+v %v", cfg, err)
	}
	if _, err := ta.config(runOptions{dir: ".", model: "elsewhere/m"}, s); err == nil {
		t.Error("an unknown provider taken")
	}
	ta.settings(t, `{"modle":"x"}`)
	if _, err := ta.app.settings(); err == nil || !strings.Contains(err.Error(), "modle") {
		t.Errorf("a typo: %v", err)
	}
}

// The check program comes from the settings file; the flag wins.
func TestCheckFromSettings(t *testing.T) {
	ta := newApp(t, "")
	prog := filepath.Join(t.TempDir(), "check")
	b, _ := json.Marshal(map[string][]string{"check": {prog}})
	ta.settings(t, string(b))
	s, err := ta.app.settings()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ flag, want []string }{{nil, []string{prog}}, {[]string{"/bin/flag", "-x"}, []string{"/bin/flag", "-x"}}} {
		cfg, err := ta.config(runOptions{dir: ".", check: c.flag}, s)
		if err != nil || !slices.Equal(cfg.Check, c.want) {
			t.Errorf("flag %v: check %v, want %v (%v)", c.flag, cfg.Check, c.want, err)
		}
	}
}

// One turn against a fake model: it reads a file with a tool, then
// answers; the answer is printed, the tool's result reached the model,
// and the tools never read the oar's own folder.
func TestRunOneTurn(t *testing.T) {
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "notes.txt"), []byte("the tide turns at six"), 0o644)
	ta := newApp(t, "")
	m := &fakeModel{steps: []oar.Response{
		calls("t1", "read", map[string]string{"path": "notes.txt"}),
		calls("t2", "read", map[string]string{"path": filepath.Join(ta.home, "auth.json")}),
		says("The tide turns at six."),
	}}
	ta.client = m
	ta.login(t)
	code := ta.main(context.Background(), []string{"run", "--dir", work, "-v", "when", "does", "the", "tide", "turn?"})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, ta.err.String())
	}
	if strings.TrimSpace(ta.out.String()) != "The tide turns at six." {
		t.Errorf("printed %q", ta.out.String())
	}
	if len(m.reqs) != 3 {
		t.Fatalf("%d model calls", len(m.reqs))
	}
	var names []string
	for _, d := range m.reqs[0].Tools {
		names = append(names, d.Name)
	}
	if strings.Join(names, ",") != "read,grep,glob,keep" {
		t.Errorf("tools %v", names)
	}
	if !strings.Contains(m.reqs[0].Messages[0].Content[0].Text, "when does the tide turn?") {
		t.Errorf("prompt %+v", m.reqs[0].Messages[0])
	}
	result := func(i int) oar.Block {
		msgs := m.reqs[i].Messages
		return msgs[len(msgs)-1].Content[0]
	}
	if r := result(1); r.Type != "tool_result" || !strings.Contains(r.Content, "the tide turns at six") {
		t.Errorf("first result %+v", r)
	}
	if r := result(2); !r.IsError || strings.Contains(r.Content, "oauth") {
		t.Errorf("the login was read: %+v", r)
	}
	if !strings.Contains(ta.err.String(), "· read") || !strings.Contains(ta.err.String(), "auth: Claude subscription login") {
		t.Errorf("verbose: %q", ta.err.String())
	}
}

// A chat: one turn per line, the same conversation, until an empty line.
func TestChat(t *testing.T) {
	ta := newApp(t, "first\nsecond\n\nnever\n")
	m := &fakeModel{steps: []oar.Response{says("one"), says("two")}}
	ta.client = m
	ta.vars["ANTHROPIC_API_KEY"] = "k"
	if code := ta.main(context.Background(), []string{"run", "--chat", "--dir", t.TempDir()}); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.err.String())
	}
	if ta.out.String() != "one\ntwo\n" || len(m.reqs) != 2 || len(m.reqs[1].Messages) != 3 {
		t.Errorf("printed %q, %d calls", ta.out.String(), len(m.reqs))
	}
}

// A run stopped (Ctrl-C) exits 130, without a long error.
func TestStopped(t *testing.T) {
	ta := newApp(t, "")
	ta.client = &fakeModel{}
	ta.vars["ANTHROPIC_API_KEY"] = "k"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if code := ta.main(ctx, []string{"run", "--dir", t.TempDir(), "hi"}); code != 130 || strings.TrimSpace(ta.err.String()) != "oar: stopped" {
		t.Errorf("exit %d: %q", code, ta.err.String())
	}
}

func TestOneLine(t *testing.T) {
	if got := oneLine("a\n  b", 10); got != "a b" {
		t.Errorf("%q", got)
	}
	if got := oneLine("ååå", 3); got != "å…" {
		t.Errorf("cut inside a character: %q", got)
	}
}

// A run's marks are kept per working folder in the oar's folder, between
// runs: oar keep list shows them (as JSON too), oar keep --drop lets one go.
func TestKeep(t *testing.T) {
	work := t.TempDir()
	ta := newApp(t, "")
	ta.client = &fakeModel{steps: []oar.Response{
		calls("t1", "keep", map[string]string{"text": "Names stay in ASCII.", "kind": "decision"}),
		says("Kept."),
	}}
	ta.login(t)
	if code := ta.main(context.Background(), []string{"run", "--dir", work, "keep the name decision"}); code != 0 {
		t.Fatalf("run: exit %d: %s", code, ta.err.String())
	}
	list := func(args ...string) string {
		t.Helper()
		ta.out.Reset()
		if code := ta.main(context.Background(), append([]string{"keep", "list", "--dir", work}, args...)); code != 0 {
			t.Fatalf("keep list: exit %d: %s", code, ta.err.String())
		}
		return ta.out.String()
	}
	if out := list(); !strings.Contains(out, "k1  decision") || !strings.Contains(out, "    Names stay in ASCII.") || !strings.Contains(out, "1 marks, 20 of 4096 bytes.") {
		t.Errorf("list: %q", out)
	}
	var ms []oar.Mark
	if err := json.Unmarshal([]byte(list("--json")), &ms); err != nil || len(ms) != 1 || ms[0].ID != "k1" || ms[0].Text != "Names stay in ASCII." {
		t.Errorf("json: %+v %v", ms, err)
	}
	// another folder has none
	ta.out.Reset()
	if code := ta.main(context.Background(), []string{"keep", "list", "--dir", t.TempDir()}); code != 0 || !strings.Contains(ta.out.String(), "No marks.") {
		t.Errorf("another folder: %d %q", code, ta.out.String())
	}
	// drop: an unknown id fails, a known one goes
	if code := ta.main(context.Background(), []string{"keep", "--dir", work, "--drop", "k9"}); code != 1 || !strings.Contains(ta.err.String(), "no mark k9") {
		t.Errorf("drop k9: %d %q", code, ta.err.String())
	}
	ta.out.Reset()
	if code := ta.main(context.Background(), []string{"keep", "--dir", work, "--drop", "k1"}); code != 0 || !strings.Contains(ta.out.String(), "Dropped k1.") {
		t.Errorf("drop k1: %d %q", code, ta.out.String())
	}
	if out := list("--json"); strings.TrimSpace(out) != "[]" {
		t.Errorf("after the drop: %q", out)
	}
	// called wrong
	for _, args := range [][]string{{"keep"}, {"keep", "list", "--drop", "k1"}, {"keep", "list", "extra"}} {
		if code := ta.main(context.Background(), args); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// oar tools lists the live tools of the folders and the files skipped;
// a run with bash offers them.
func TestLiveTools(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "hello.md"), []byte("---\nname: hello\ndescription: Greet someone.\nparameters: {\"type\":\"object\",\"properties\":{\"who\":{\"type\":\"string\"}}}\n---\necho \"hello $ARG_WHO\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "grep.md"), []byte("---\nname: grep\ndescription: mine\n---\necho\n"), 0o644)
	ta := newApp(t, "")
	if code := ta.main(context.Background(), []string{"tools"}); code != 0 || !strings.Contains(ta.out.String(), "No tool folders") {
		t.Errorf("no folders: %d %q", code, ta.out.String())
	}
	ta = newApp(t, "")
	ta.settings(t, `{"tool_dirs":[`+jsonString(dir)+`]}`)
	if code := ta.main(context.Background(), []string{"tools"}); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.err.String())
	}
	out := ta.out.String()
	if !strings.Contains(out, "hello  Greet someone.") || !strings.Contains(out, filepath.Join(dir, "hello.md")) ||
		!strings.Contains(out, "skipped: "+filepath.Join(dir, "grep.md")+": the name grep is taken by a built-in tool") {
		t.Errorf("oar tools:\n%s", out)
	}
	ta.out.Reset()
	if code := ta.main(context.Background(), []string{"tools", "--json", "--tool-dir", dir}); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.err.String())
	}
	var got struct {
		Tools   []struct{ Name, File string }
		Skipped []struct{ File, Why string }
	}
	if err := json.Unmarshal(ta.out.Bytes(), &got); err != nil || len(got.Tools) != 1 || got.Tools[0].Name != "hello" || len(got.Skipped) != 1 {
		t.Errorf("--json: %s %v", ta.out.String(), err)
	}

	m := &fakeModel{steps: []oar.Response{calls("t1", "hello", map[string]string{"who": "you"}), says("ok")}}
	ta.client = m
	ta.login(t)
	if code := ta.main(context.Background(), []string{"run", "--dir", t.TempDir(), "--tools", "read,bash", "--yes", "greet"}); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.err.String())
	}
	msgs := m.reqs[1].Messages
	if r := msgs[len(msgs)-1].Content[0]; r.IsError || strings.TrimSpace(r.Content) != "hello you" {
		t.Errorf("the live tool in a run: %+v", r)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
