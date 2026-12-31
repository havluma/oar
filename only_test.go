package oar

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Config.Only offers just the named tools of the oar's own, says only
// those in the system prompt, and refuses a name it does not know.
func TestOnly(t *testing.T) {
	dir := t.TempDir()
	extra := Tool{Def: ToolDef{Name: "extra", InputSchema: schema(`{"type":"object"}`)}}
	cfg := Config{Dir: dir, Only: []string{"read", "glob"}, Tools: []Tool{extra}, Client: &fakeModel{}}
	var names []string
	for _, tl := range configTools(cfg, dir, markStoreOf(cfg)) {
		names = append(names, tl.Def.Name)
	}
	if want := []string{"read", "glob", "keep", "extra"}; !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
	sys := System(cfg, dir)
	if !strings.Contains(sys, "Tools: read (text files and pictures), glob (find files by name), keep (") || strings.Contains(sys, "bash") {
		t.Errorf("system prompt: %s", sys)
	}
	// without bash, read's hints point at the tools there are
	_ = os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	read := configTools(cfg, dir, markStoreOf(cfg))[0]
	if _, err := runTool(t, read, `{"path":"sub"}`); err == nil || strings.Contains(err.Error(), "bash") || !strings.Contains(err.Error(), "glob") {
		t.Errorf("read of a folder: %v", err)
	}
	// nothing at all: the prompt says so
	if sys := System(Config{Only: []string{}, NoKeep: true}, dir); !strings.Contains(sys, "Tools: none.") {
		t.Errorf("no tools: %s", sys)
	}
	cfg.Only = []string{"read", "shell"}
	if _, err := Open(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), `"shell"`) {
		t.Errorf("an unknown tool: %v", err)
	}
	// nil: all of them, as before (and keep)
	cfg.Only, cfg.Tools = nil, nil
	if n := len(configTools(cfg, dir, markStoreOf(cfg))); n != 5 {
		t.Errorf("all tools: %d", n)
	}
	// NoKeep: no keep tool
	cfg.NoKeep = true
	if n := len(configTools(cfg, dir, markStoreOf(cfg))); n != 4 || markStoreOf(cfg) != nil {
		t.Errorf("without keep: %d", n)
	}
}

// Config.AskHow describes the question tool; without it the description
// is the oar's own.
func TestAskHow(t *testing.T) {
	dir := t.TempDir()
	ask := func(Question) (string, error) { return "", nil }
	find := func(cfg Config) string {
		for _, tl := range configTools(cfg, dir, markStoreOf(cfg)) {
			if tl.Def.Name == "question" {
				return tl.Def.Description
			}
		}
		return ""
	}
	if d := find(Config{Dir: dir, Ask: ask}); d != AskDefault {
		t.Errorf("default: %q", d)
	}
	if d := find(Config{Dir: dir, Ask: ask, AskHow: "Ask the team."}); d != "Ask the team." {
		t.Errorf("own: %q", d)
	}
}

// Home is OAR_HOME or oar in the config folder; the auth file is in it
// unless OAR_AUTH_FILE says otherwise.
func TestHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "o")
	env := func(k string) string { return map[string]string{"OAR_HOME": home}[k] }
	if Home(env) != home || AuthFile(env) != filepath.Join(home, "auth.json") {
		t.Errorf("home %s, auth %s", Home(env), AuthFile(env))
	}
	if h := Home(func(string) string { return "" }); filepath.Base(h) != "oar" {
		t.Errorf("default home %s", h)
	}
}

// A login that is gone (no network: the file holds none) names the command that signs in again.
func TestRelogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	_ = os.WriteFile(path, []byte(`{}`), 0o600)
	s := NewSubscription(path)
	s.loaded, s.access, s.expires = true, "a", 1
	_, err := s.Token(context.Background(), false)
	if !errors.Is(err, ErrNoCredentials) || !strings.Contains(err.Error(), "(oar login)") {
		t.Errorf("default: %v", err)
	}
	s.Relogin = "tool login"
	s.loaded = true
	_, err = s.Token(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "(tool login)") {
		t.Errorf("own: %v", err)
	}
}
