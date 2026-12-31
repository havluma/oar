package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFence(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir()) // long names: fence compares the resolved dir
	if err != nil {
		t.Fatal(err)
	}
	pol := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(pol, vessels(map[string]any{"root": root, "write": []string{}, "protect": []string{}}), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(root), "elsewhere.txt")
	call := func(tool string, input map[string]string) string {
		b, _ := json.Marshal(map[string]any{"tool": tool, "input": input, "dir": root})
		return string(b)
	}
	listed := filepath.Join(t.TempDir(), "listed.json")
	if err := os.WriteFile(listed, vessels(map[string]any{"root": root, "tools": []string{"question"}}), 0o644); err != nil {
		t.Fatal(err)
	}
	live := func(tool, command string, input map[string]string) string {
		var env []string
		for k, v := range input {
			env = append(env, "ARG_"+strings.ToUpper(k)+"="+v)
		}
		b, _ := json.Marshal(map[string]any{"tool": tool, "input": input, "dir": root,
			"live": map[string]any{"command": command, "script": "", "env": env}})
		return string(b)
	}
	liveScript := func(text string) string {
		sp := filepath.Join(t.TempDir(), "s.sh")
		if err := os.WriteFile(sp, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(map[string]any{"tool": "s", "input": map[string]string{}, "dir": root,
			"live": map[string]any{"command": "", "script": sp, "env": []string{}}})
		return string(b)
	}
	for _, c := range []struct {
		name, stdin string
		policy      string
		want        int // 0 allowed, else refused
	}{
		{"write outside", call("write", map[string]string{"path": outside, "content": "x"}), pol, 1},
		{"write inside", call("write", map[string]string{"path": "a.txt", "content": "x"}), pol, 0},
		{"edit outside", call("edit", map[string]string{"path": outside}), pol, 1},
		{"read inside", call("read", map[string]string{"path": "a.txt"}), pol, 0},
		{"ls outside", call("ls", map[string]string{"path": filepath.Dir(root)}), pol, 1},
		{"bash rm -rf /", call("bash", map[string]string{"command": "rm -rf /"}), pol, 1},
		{"bash ls", call("bash", map[string]string{"command": "ls"}), pol, 0},
		{"unknown tool", call("question", map[string]string{"path": outside}), pol, 1},
		{"listed tool", call("question", map[string]string{"path": outside}), listed, 0},
		{"live refused command", live("wc", "rm -rf /", map[string]string{"path": "a.txt"}), pol, 1},
		{"live refused value", live("wc", `wc -w "$ARG_PATH"`, map[string]string{"path": "rm -rf /"}), pol, 1},
		{"live fine command", live("wc", `wc -w "$ARG_PATH"`, map[string]string{"path": "a.txt"}), pol, 0},
		{"live refused script", liveScript("rm -rf /\n"), pol, 1},
		{"live fine script", liveScript("# count\nls\n"), pol, 0},
		{"bad stdin", "{not json", pol, 2},
		{"no dir", `{"tool":"read","input":{"path":"a"}}`, pol, 2},
		{"bad policy", call("read", map[string]string{"path": "a.txt"}), filepath.Join(root, "missing.json"), 2},
	} {
		var out strings.Builder
		got := run([]string{c.policy}, strings.NewReader(c.stdin), &out)
		if (got == 0) != (c.want == 0) || (c.want == 2 && got != 2) {
			t.Errorf("%s: exit %d, want %d (%s)", c.name, got, c.want, out.String())
		}
		if got != 0 && strings.TrimSpace(out.String()) == "" {
			t.Errorf("%s: refused without a reason", c.name)
		}
	}
}

// TestDeeperRoot: a deeper glob root wins over a shallower but longer root.
func TestDeeperRoot(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "longname", "work")
	extra := filepath.Join(tmp, "extra")
	for _, d := range []string{dir, extra} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pol := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(pol, vessels(
		map[string]any{"root": filepath.Join(tmp, "longname")},
		map[string]any{"root": filepath.Join(tmp, "*", "work"), "write": []string{dir, extra}},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"tool": "write", "dir": dir,
		"input": map[string]string{"path": filepath.Join(extra, "a.txt"), "content": "x"}})
	var out strings.Builder
	if got := run([]string{pol}, strings.NewReader(string(b)), &out); got != 0 {
		t.Errorf("write in the glob entry's dir: exit %d (%s), want 0", got, out.String())
	}
}

// TestNoVessels: a flat policy file without vessels is a broken check.
func TestNoVessels(t *testing.T) {
	pol := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(pol, []byte(`{"write":["/tmp"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"tool": "read", "dir": t.TempDir(), "input": map[string]string{"path": "a.txt"}})
	var out strings.Builder
	if got := run([]string{pol}, strings.NewReader(string(b)), &out); got != 2 || !strings.Contains(out.String(), "no vessels") {
		t.Errorf("flat policy: exit %d (%s), want 2 and no vessels", got, out.String())
	}
}

// TestPolicyDir: a policy folder joins its *.json files in name order,
// skips *.tmp, and a bad file is a broken check.
func TestPolicyDir(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootA, rootB := filepath.Join(tmp, "a"), filepath.Join(tmp, "b")
	for _, d := range []string{rootA, rootB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	for name, b := range map[string][]byte{
		"a.json":     vessels(map[string]any{"root": rootA, "tools": []string{"question"}}),
		"b.json":     vessels(map[string]any{"root": rootB}),
		"c.json.tmp": []byte("{half"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	call := func(d string) string {
		b, _ := json.Marshal(map[string]any{"tool": "question", "dir": d, "input": map[string]string{}})
		return string(b)
	}
	var out strings.Builder
	if got := run([]string{dir}, strings.NewReader(call(rootA)), &out); got != 0 {
		t.Errorf("a's call: exit %d (%s), want 0", got, out.String())
	}
	out.Reset()
	if got := run([]string{dir}, strings.NewReader(call(rootB)), &out); got != 1 || !strings.Contains(out.String(), "not in the policy") {
		t.Errorf("b's call: exit %d (%s), want 1 not in the policy", got, out.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "c.json"), []byte("{half"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if got := run([]string{dir}, strings.NewReader(call(rootA)), &out); got != 0 {
		t.Errorf("bad c.json, a's call: exit %d (%s), want 0", got, out.String())
	}
	out.Reset() // c.json would have named rootC: its calls refuse, saying so
	if got := run([]string{dir}, strings.NewReader(call(filepath.Join(tmp, "c"))), &out); got != 1 || !strings.Contains(out.String(), "skipped: c.json") {
		t.Errorf("bad c.json, c's call: exit %d (%s), want 1 skipped: c.json", got, out.String())
	}
}

// TestPickTie: the same root in two entries is ambiguous: refused.
func TestPickTie(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pol := filepath.Join(t.TempDir(), "p.json")
	b := vessels(map[string]any{"root": root, "tools": []string{"question"}}, map[string]any{"root": root})
	if err := os.WriteFile(pol, b, 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := json.Marshal(map[string]any{"tool": "question", "dir": root, "input": map[string]string{}})
	var out strings.Builder
	if got := run([]string{pol}, strings.NewReader(string(c)), &out); got != 1 || !strings.Contains(out.String(), "no policy") {
		t.Errorf("tie: exit %d (%s), want 1 no policy", got, out.String())
	}
}

// vessels is a policy file of the entries.
func vessels(entries ...map[string]any) []byte {
	b, _ := json.Marshal(map[string]any{"vessels": entries})
	return b
}

// TestVessels: the call's dir picks the entry: (a) nested roots, the
// longest wins; (b) a glob root; (c) no root, refused; (d) oar home protected.
func TestVessels(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(tmp, "outer")
	inner := filepath.Join(outer, "inner")
	globbed := filepath.Join(tmp, "chores", "abc", "work", "sub")
	other := filepath.Join(tmp, "other")
	for _, d := range []string{inner, globbed, other, filepath.Join(tmp, "home")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pol := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(pol, vessels(
		map[string]any{"root": outer},
		map[string]any{"root": inner, "tools": []string{"question"}},
		map[string]any{"root": filepath.Join(tmp, "chores", "*", "work"), "tools": []string{"question"}},
		map[string]any{"root": filepath.Join(tmp, "home"), "protect": []string{filepath.Join(tmp, "oarhome")},
			"write": []string{tmp}},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	call := func(tool, dir string, input map[string]string) string {
		b, _ := json.Marshal(map[string]any{"tool": tool, "input": input, "dir": dir})
		return string(b)
	}
	for _, c := range []struct {
		name, stdin, want string // want "" allowed, else in the refusal
	}{
		{"a inner wins", call("question", inner, nil), ""},
		{"a outer own lists", call("question", outer, nil), "not in the policy"},
		{"b glob root", call("question", globbed, nil), ""},
		{"c no root", call("read", other, map[string]string{"path": "a.txt"}), "no policy"},
		{"d oar home", call("write", filepath.Join(tmp, "home"),
			map[string]string{"path": filepath.Join(tmp, "oarhome", "config.json")}), "never changed"},
	} {
		var out strings.Builder
		got := run([]string{pol}, strings.NewReader(c.stdin), &out)
		if c.want == "" && got != 0 || c.want != "" && (got != 1 || !strings.Contains(out.String(), c.want)) {
			t.Errorf("%s: exit %d (%s), want %q", c.name, got, out.String(), c.want)
		}
	}
}
