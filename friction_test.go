package oar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The guard judges the command words: not a heredoc's body, not a quoted
// string or regex; a names-only env listing passes; refusals name the verb.
func TestGuardJudgesCommandWords(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "vessels", "d", "work")
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(filepath.Join(home, "sessions"), 0o755)
	g := Guard{Root: work, Protect: []string{home}, Program: "maren"}
	h := filepath.ToSlash(home)
	for _, c := range []string{
		"python - <<'EOF'\nimport os\nos.remove('" + h + "/sessions/a.toml')\nprint('rm -rf x')\nEOF",
		"cat > x.py <<EOF\nopen('" + h + "/sessions/a.toml', 'w')\nEOF\npython x.py --dry",
		"python -c \"print('rm -rf /')\"",
		"git rm -rqf old",
		`grep -rn 'secret\|Credential' .`,
		`grep -n "\.env" *.go`,
		"env | cut -d= -f1 | grep -i key",
		"printenv | cut -d '=' -f 1",
		"cd " + h + "/vessels/d && ls",
		"wc -l " + h + "/sessions/*",
		"find " + h + " -name '*.toml' | head",
	} {
		if why := g.Command(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	for _, c := range []string{
		"rm -rf x", "bash -c 'rm -rf x'", "find . -exec rm -rf {} +", "ls | xargs rm -rf", "env", "env | sort", "cat .env",
		"cat <<EOF > " + h + "/sessions/a.toml\nx\nEOF",
	} {
		if g.Command(c) == "" {
			t.Errorf("%q not refused", c)
		}
	}
	if why := g.Command("mkdir ../side"); !strings.Contains(why, "mkdir") || !strings.Contains(why, "not ../") {
		t.Errorf("mkdir ../side: %q", why)
	}
}

// The edit tool matches CRLF and LF alike and keeps the file's line ends.
func TestEditKeepsCRLF(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "f.txt")
	_ = os.WriteFile(f, []byte("one\r\ntwo\r\nthree\r\n"), 0o644)
	tools := Tools(Guard{Root: root}, os.Environ(), nil)
	if _, err := run(t, tools, "edit", map[string]any{"path": "f.txt", "edits": []map[string]string{{"oldText": "one\ntwo", "newText": "1\n2"}}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != "1\r\n2\r\nthree\r\n" {
		t.Errorf("got %q", b)
	}
}

// Python in the bash tool reads and prints UTF-8.
func TestBashPythonUTF8(t *testing.T) {
	out, err := run(t, Tools(Guard{Root: t.TempDir()}, nil, nil), "bash", map[string]string{"command": "echo $PYTHONUTF8"})
	if err != nil || strings.TrimSpace(out) != "1" {
		t.Errorf("%q %v", out, err)
	}
}
