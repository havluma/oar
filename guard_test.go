package oar

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The tools refuse paths outside the working folder: "..", absolute
// paths, ~ and links that point out.
func TestGuardKeepsToTheWorktree(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("no"), 0o644)
	g := Guard{Root: root}
	for _, p := range []string{"a.txt", "sub/b.txt", filepath.Join(root, "c.txt"), "sub/../d.txt", "."} {
		if _, err := g.Path(p, true); err != nil {
			t.Errorf("%s refused: %v", p, err)
		}
	}
	for _, p := range []string{"../x.txt", filepath.Join(outside, "secret.txt"), "~/x", "sub/../../x", "/"} {
		if _, err := g.Path(p, false); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s allowed (%v)", p, err)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Path("out/secret.txt", false); err == nil {
			t.Error("a link pointing outside was followed")
		}
		if _, err := g.Path("out/new.txt", true); err == nil {
			t.Error("a new file behind a link pointing outside was allowed")
		}
	}
}

// With Write set, the working folder is only read; changes go to Write.
func TestGuardWriteRoots(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	g := Guard{Root: root, Write: []string{work}}
	if _, err := g.Path("a.txt", false); err != nil {
		t.Errorf("reading the folder refused: %v", err)
	}
	if _, err := g.Path("a.txt", true); err == nil {
		t.Error("changing the user's checkout allowed")
	}
	if _, err := g.Path(filepath.Join(work, "x"), true); err != nil {
		t.Errorf("changing its own work folder refused: %v", err)
	}
}

func TestRefuse(t *testing.T) {
	for _, c := range []string{"rm -rf /tmp/x", "cd a && rm -fr b", "rm -r -f x", "rm -Rf x", "git push --force origin main", "git push -f", "git push origin +main", "git config --global user.name x"} {
		if Refuse(c) == "" {
			t.Errorf("%q not refused", c)
		}
	}
	for _, c := range []string{"rm a.txt", "rm -r build", "git push origin HEAD", "go test ./...", "git config user.name x"} {
		if why := Refuse(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
}

func TestRefuseGoWrites(t *testing.T) {
	for _, c := range []string{"sed -i 's/a/b/' x.go", "cat > a.go <<EOF\npackage a\nEOF", "echo x >> pkg/a_test.go", `python3 -c "open('a.go','w')"`, "python3 <<EOF\nopen('a.go','w')\nEOF", "echo x | tee a.go", "perl -pi -e 's/a/b/' a.go"} {
		if why := Refuse(c); !strings.Contains(why, "edit or write tool") {
			t.Errorf("%q not refused: %q", c, why)
		}
	}
	for _, c := range []string{"sed -n '1,5p' a.go", "grep -n foo a.go", "gofmt -w a.go", "go fmt ./...", "goimports -w a.go", "git diff a.go", "sed -i 's/a/b/' NOW.md", "cat > notes.md <<EOF\nsee a.go\nEOF", "cat a.go > out.txt"} {
		if why := Refuse(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
}

func TestRefuseKillByName(t *testing.T) {
	for _, c := range []string{
		"taskkill //IM vessel.exe //F", "taskkill /IM oar.exe", "taskkill /F /IM Vessel.EXE /T", "TASKKILL /im maren", `taskkill /IM "carrier.exe"`,
		"taskkill /IM node.exe", `taskkill /FI "IMAGENAME eq vessel.exe"`, "cd x && taskkill -IM oar.exe",
		"Stop-Process -Name vessel", "Stop-Process -Force -Name oar.exe", "Stop-Process -Name node", `Stop-Process -Name "Maren"`,
		"pkill vessel", "pkill -9 oar", "pkill -f carrier", "killall node", "killall -9 VESSEL.exe", "echo hi; pkill maren",
	} {
		why := refuse(c, "maren")
		if !strings.Contains(why, "by its PID") || !strings.Contains(why, "maren stop <name>") {
			t.Errorf("%q not refused as a kill by name: %q", c, why)
		}
	}
	for _, c := range []string{
		"taskkill /PID 123", "taskkill //PID 123 //F", "taskkill /F /PID 4242 /T", "Stop-Process -Id 123",
		"kill 123", "kill -9 4242", "pkillx", "ps | grep oar", "tasklist | grep node",
		"go build -o oar.exe .", "oar.exe --help", "git log --oneline", "taskkill /PID 12 && echo vessel",
	} {
		if why := Refuse(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
}

// The shared Go caches are never touched; az is not blocked in code.
func TestRefuseCaches(t *testing.T) {
	for _, c := range []string{
		"go clean -cache", "go clean -modcache", "go clean -testcache ./...", "cd x && go clean -cache -i",
	} {
		if why := Refuse(c); why == "" || !strings.Contains(why, ":") {
			t.Errorf("%q not refused (or without a better way): %q", c, why)
		}
	}
	for _, c := range []string{
		"go clean", "go build -a ./...", "az webapp list", "az account show", "az account set -s dev",
		"az webapp log tail -n x", "az login", "az monitor metrics list --resource x", "echo restart",
		"az webapp restart -g prod -n shop", "az group delete -n rg", "az keyvault secret set --name x",
	} {
		if why := Refuse(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
}

// Changing Azure resources is not refused by the guard.
func TestGuardAllowsAzChange(t *testing.T) {
	g := Guard{Root: t.TempDir()}
	if why := g.Command("az webapp config set -g x -n y"); why != "" {
		t.Errorf("az webapp config set refused: %s", why)
	}
}

// Looking is free: commands that only read may name a protected folder,
// go into it, or reach it with ..; code's .Key is no secret file.
// Touching it is refused, and every refusal says the better way.
func TestGuardLookingIsFree(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "vessels", "d", "work")
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(filepath.Join(home, "sessions"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "vessels", "d", "chore.log"), []byte("x"), 0o644)
	g := Guard{Root: work, Protect: []string{home}, Program: "maren"}
	h := filepath.ToSlash(home)
	for _, c := range []string{
		"ls ../..",
		"cd .. && ls && cat chore.log",
		"cat ../chore.log",
		"grep -rn refused " + h + "/vessels/*/chore.log",
		"tail -5 " + h + "/vessels/d/chore.log | grep x",
		"git log --oneline -3 && ls ../../",
		"cd " + h + "/sessions && git status",
		"git -C " + h + " log -1",
		"git diff ../x ../y",
		`go run . -f '{{.Key}}'`,
		`grep -n "opts.Key" *.go`,
		"grep -rn m.Key .",
		"maren list && cat " + h + "/sessions/a.toml",
	} {
		if why := g.Command(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	for _, c := range []string{
		"echo x > ../c1.py",
		"cp a.py ../a1.py",
		"rm " + h + "/sessions/a.toml",
		"cd .. && touch x",
		"cd " + h + "/sessions && rm a.toml",
		"git -C " + h + " commit -am x",
		"mv x " + h + "/vessels/d/chore.log",
	} {
		why := g.Command(c)
		if why == "" {
			t.Errorf("%q not refused", c)
		} else if !strings.Contains(why, "maren stop <name>") || !strings.Contains(why, filepath.ToSlash(work)) && !strings.Contains(why, work) {
			t.Errorf("%q: no better way in %q", c, why)
		}
	}
	// a real secrets file is still refused
	_ = os.WriteFile(filepath.Join(work, "server.key"), []byte("k"), 0o644)
	if why := g.Command("cat server.key"); !strings.Contains(why, "secrets") {
		t.Errorf("cat server.key: %q", why)
	}
	if why := g.Command("cat certs/prod.pfx"); !strings.Contains(why, "secrets") {
		t.Errorf("cat certs/prod.pfx: %q", why)
	}
}

func run(t *testing.T, tools []Tool, name string, input any) (string, error) {
	t.Helper()
	b, _ := json.Marshal(input)
	for _, x := range tools {
		if x.Def.Name == name {
			return x.Run(context.Background(), b)
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

func TestTools(t *testing.T) {
	root := t.TempDir()
	tools := Tools(Guard{Root: root}, os.Environ(), nil)
	if _, err := run(t, tools, "write", map[string]string{"path": "d/f.txt", "content": "one\ntwo\nthree\n"}); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, tools, "read", map[string]any{"path": "d/f.txt", "offset": 2, "limit": 1})
	if err != nil || out != "two" {
		t.Errorf("read: %q %v", out, err)
	}
	// edits: exact, unique, not overlapping
	if _, err := run(t, tools, "edit", map[string]any{"path": "d/f.txt", "edits": []map[string]string{{"oldText": "o", "newText": "0"}}}); err == nil {
		t.Error("an oldText found twice was replaced")
	}
	if _, err := run(t, tools, "edit", map[string]any{"path": "d/f.txt", "edits": []map[string]string{{"oldText": "one\ntwo", "newText": "x"}, {"oldText": "two\nthree", "newText": "y"}}}); err == nil {
		t.Error("overlapping edits made")
	}
	if _, err := run(t, tools, "edit", map[string]any{"path": "d/f.txt", "edits": []map[string]string{{"oldText": "one", "newText": "1"}, {"oldText": "three", "newText": "3"}}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "d/f.txt")); string(b) != "1\ntwo\n3\n" {
		t.Errorf("after edit: %q", b)
	}
	// an edit's newText does not move the next edit
	_, _ = run(t, tools, "write", map[string]string{"path": "g.txt", "content": "a b"})
	if _, err := run(t, tools, "edit", map[string]any{"path": "g.txt", "edits": []map[string]string{{"oldText": "a", "newText": "b b"}, {"oldText": " b", "newText": " c"}}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "g.txt")); string(b) != "b b c" {
		t.Errorf("edits landed wrong: %q", b)
	}
	if _, err := run(t, tools, "read", map[string]string{"path": "d"}); err == nil {
		t.Error("read a folder")
	}
	if _, err := run(t, tools, "write", map[string]string{"path": "../out.txt", "content": "x"}); err == nil {
		t.Error("wrote outside the folder")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "out.txt")); err == nil {
		t.Error("the file outside exists")
	}
	if _, err := run(t, tools, "read", map[string]any{"path": "/etc/hostname"}); err == nil {
		t.Error("read outside the folder")
	}
	if runtime.GOOS == "windows" {
		return
	}
	out, err = run(t, tools, "bash", map[string]string{"command": "pwd; echo hi >&2"})
	if err != nil || !strings.Contains(out, root) || !strings.Contains(out, "hi") {
		t.Errorf("bash: %q %v", out, err)
	}
	if _, err := run(t, tools, "bash", map[string]string{"command": "exit 3"}); err == nil || !strings.Contains(err.Error(), "exit code 3") {
		t.Errorf("bash exit: %v", err)
	}
	if _, err := run(t, tools, "bash", map[string]string{"command": "rm -rf " + root}); err == nil {
		t.Error("rm -rf ran")
	}
	if _, err := os.Stat(root); err != nil {
		t.Error("the folder is gone")
	}
	if _, err := run(t, tools, "bash", map[string]any{"command": "sleep 5", "timeout": 0.2}); err == nil || !strings.Contains(err.Error(), "killed after 0.2s: timeout") {
		t.Errorf("bash timeout: %v", err)
	}
}

func TestReadCutsLongFiles(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("line\n", 3000)), 0o644)
	out, err := run(t, Tools(Guard{Root: root}, nil, nil), "read", map[string]string{"path": "big.txt"})
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if l == "line" {
			n++
		}
	}
	if err != nil || !strings.Contains(out, "[cut: 1001 more lines; read on with offset 2001]") || n != maxLines {
		t.Errorf("read of a long file: %d lines, %v\n%s", n, err, out[len(out)-80:])
	}
}

// One huge line (a minified file) is cut, not left out.
func TestReadCutsAHugeLine(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "min.js"), []byte(strings.Repeat("x", 3*maxBytes)+"\nend"), 0o644)
	out, err := run(t, Tools(Guard{Root: root}, nil, nil), "read", map[string]string{"path": "min.js"})
	if err != nil || len(out) < maxBytes || len(out) > maxBytes+200 || !strings.Contains(out, "the line goes on") {
		t.Errorf("%d bytes, %v", len(out), err)
	}
}

// The resolved folders are remembered: the guard answers the same with
// them remembered as when it resolves them for every check, and a folder
// made after the first check is seen as it is then.
func TestGuardRemembersRootsSameAnswers(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "work")
	read := filepath.Join(home, "read")
	later := filepath.Join(home, "later")
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(read, 0o755)
	words := filepath.Join(home, "WORDS.md")
	token := filepath.Join(home, "token")
	_ = os.WriteFile(words, []byte("w"), 0o644)
	_ = os.WriteFile(token, []byte("t"), 0o644)
	g := Guard{Root: work, Write: []string{work, later}, Read: []string{read}, Protect: []string{home}, Allow: []string{words}, Secrets: []string{token}}
	paths := []string{"a.go", "sub/b.go", "..", "../read/x", words, token, filepath.Join(home, "state.json"), filepath.Join(later, "x"), "~/x", "/"}
	commands := []string{"cat a.go", "echo x > " + words, "echo x > " + filepath.Join(home, "s"), "cat " + token, "rm " + filepath.Join(home, "s"), "go test ./..."}
	answers := func(fresh bool) []string {
		var out []string
		for _, p := range paths {
			for _, write := range []bool{false, true} {
				if fresh {
					roots.Clear()
				}
				got, err := g.Path(p, write)
				out = append(out, fmt.Sprint(got, err))
			}
		}
		for _, c := range commands {
			if fresh {
				roots.Clear()
			}
			out = append(out, g.Command(c))
		}
		return out
	}
	check := func() {
		t.Helper()
		want := answers(true)
		answers(false) // fill the cache
		for i, got := range answers(false) {
			if got != want[i] {
				t.Errorf("answer %d: remembered %q, fresh %q", i, got, want[i])
			}
		}
	}
	check()
	if err := os.MkdirAll(later, 0o755); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := g.Path(filepath.Join(later, "x"), true); err != nil {
		t.Errorf("a write folder made later refused: %v", err)
	}
}

// A remembered folder is what resolving it anew gives: an existing one, a
// missing one, a relative one and one behind a link (where links can be
// made).
func TestResolveRootIsResolve(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	_ = os.MkdirAll(real, 0o755)
	cases := []string{real, real + string(filepath.Separator), filepath.Join(dir, "missing", "x"), ".", "sub/.."}
	if link := filepath.Join(dir, "link"); os.Symlink(real, link) == nil {
		cases = append(cases, link, filepath.Join(link, "new"))
	}
	for _, p := range cases {
		want := resolve(filepath.Clean(p))
		for i := 0; i < 2; i++ { // fresh, then remembered
			if got := resolveRoot(p); got != want {
				t.Errorf("resolveRoot(%q) = %q, want %q", p, got, want)
			}
		}
	}
	if _, ok := roots.Load("."); ok {
		t.Error("a relative folder was remembered")
	}
	if _, ok := roots.Load(filepath.Join(dir, "missing", "x")); ok {
		t.Error("a missing folder was remembered")
	}
}

// The vessel command's own acts (install, say ...) pass into a vessel's
// folder, bare or by full path; a hand's write there stays refused.
func TestGuardVesselActs(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "vessels", "d", "work")
	_ = os.MkdirAll(filepath.Join(home, "vessels", "x"), 0o755)
	_ = os.MkdirAll(work, 0o755)
	g := Guard{Root: work, Write: []string{work}, Protect: []string{home}, Program: "maren"}
	x, w := filepath.ToSlash(filepath.Join(home, "vessels", "x")), filepath.ToSlash(work)
	for _, c := range []string{
		`"C:/Programs/maren/vessel.exe" install ` + x + " " + w + "/out/x",
		"vessel install --skill " + x + " craft",
		"VESSEL_NAME=harbor vessel say " + x + " hi && vessel wake " + x + "; vessel end " + x + "; vessel stop " + x,
	} {
		if why := g.Command(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	for _, c := range []string{
		"cp f " + x + "/vessel.toml",
		"vessel say " + x + " hi > " + x + "/voice.md",
	} {
		if why := g.Command(c); why == "" {
			t.Errorf("%q allowed", c)
		}
	}
}

// Clear writers (mkdir, git clone, cp, redirections ...) are refused when
// their target is outside the write folders; reading anywhere, and
// writing inside, stay allowed.
func TestGuardWritersStayInside(t *testing.T) {
	home, other := t.TempDir(), filepath.ToSlash(t.TempDir())
	work := filepath.Join(home, "vessels", "d", "work")
	_ = os.MkdirAll(work, 0o755)
	g := Guard{Root: work, Write: []string{work}, Protect: []string{home}, Program: "maren"}
	w, h := filepath.ToSlash(work), filepath.ToSlash(home)
	for _, c := range []string{
		"cat " + other + "/a.go && grep -rn x " + other,
		"git -C " + other + " status && git -C " + other + " log -1 && git -C " + other + " diff",
		"go build -o " + w + "/bin/x.exe ./...",
		"mkdir -p " + w + "/a && touch a/b && echo x > " + w + "/a/c 2>&1",
		"git clone https://github.com/o/r " + w + "/r && git clone -b main " + other + " r2",
		"cp " + other + "/a.go " + w + "/a.go && mv a b && robocopy " + other + " " + w + "/x /E /MT:8",
		"ls > /dev/null 2>&1; New-Item -ItemType Directory -Path " + w + "/n",
		"git worktree add -b x " + w + "/t main",
		// read loops, $VARs set in the command, heredoc text, quoted |, cd then a relative path
		"cd " + h + "/vessels; for d in */; do [ -f \"$d/vessel.toml\" ] && echo $d; done",
		"cd " + h + "/vessels && for d in */; do d=${d%/}; [ -f $d/chore.toml ] || continue; { echo \"== $d\"; ls $d | tr '\\n' ' '; }; done",
		"W=" + w + "; O=" + h + "/vessels/o/work; mkdir -p $W/home; cp $O/home/config.toml $W/home/; : > $W/home/m.md",
		"cat > " + w + "/n.md <<'EOF'\nnever rm -rf ../trees/ here\nsource of it | bash\nEOF",
		"cd " + w + "/maren; go build -o ../bin/x.exe . ; cd ../vessel && git fetch; cd ../maren && go get x",
		"cd " + h + "/vessels/d && ls work; grep -i -E \"robocopy|tide\" chore.log > /dev/null",
		"cd " + h + "/vessels/d && export X=$(pwd)/home && echo $X 2>nul",
	} {
		if why := g.Command(c); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	for _, c := range []string{
		"mkdir " + other + "/x",
		"mkdir " + h + "/vessels/shop-api",
		"git clone https://github.com/o/r " + h + "/vessels/shop-api/repo",
		"git clone --depth 1 " + w + " " + other + "/r",
		"cp a.go " + other + "/",
		"robocopy . " + other + "/x /E",
		"touch " + other + "/t",
		"echo x >> " + other + "/log",
		"rm " + other + "/a.go",
		"del " + other + "/a.go",
		"Set-Content -Path " + other + "/a -Value x",
		"ls | Out-File " + other + "/o.txt",
		"git worktree add " + other + "/t main",
		"D=" + other + "; mkdir $D/x",
		"cd " + h + "/vessels; for d in */; do touch $d/x; done",
		"cd " + h + "/vessels; ls > list.txt",
		"bash <<'EOF'\nrm -rf x\nEOF",
		"cd " + w + "/a && mkdir ../../../x",
	} {
		if why := g.Command(c); why == "" {
			t.Errorf("%q not refused", c)
		}
	}
	if why := g.Command("cd " + other + " && mkdir $X"); !strings.Contains(why, "literal absolute path") {
		t.Errorf("a variable target: %q", why)
	}
	if runtime.GOOS == "windows" { // Git Bash paths: /c/x is C:/x
		gb := "/" + strings.ToLower(w[:1]) + w[2:]
		if why := g.Command("mkdir " + gb + "/ok"); why != "" {
			t.Errorf("git bash path inside refused: %s", why)
		}
		if why := g.Command("mkdir " + "/" + strings.ToLower(h[:1]) + h[2:] + "/vessels/x"); why == "" {
			t.Errorf("git bash path outside not refused")
		}
	}
}

func TestEditRefusesWrongShape(t *testing.T) {
	root := t.TempDir()
	tools := Tools(Guard{Root: root}, os.Environ(), nil)
	if _, err := run(t, tools, "write", map[string]string{"path": "f.txt", "content": "one\n"}); err != nil {
		t.Fatal(err)
	}
	good := []map[string]string{{"oldText": "one", "newText": "1"}}
	for name, in := range map[string]map[string]any{
		"stray key":   {"path": "f.txt", "edits": good, "new": "x"},
		"empty edits": {"path": "f.txt", "edits": []any{}},
		"no edits":    {"path": "f.txt"},
		"string":      {"path": "f.txt", "edits": "one"},
		"no oldText":  {"path": "f.txt", "edits": []map[string]string{{"newText": "1"}}},
		"edit key":    {"path": "f.txt", "edits": []map[string]string{{"oldText": "one", "newText": "1", "edit": "x"}}},
	} {
		_, err := run(t, tools, "edit", in)
		if err == nil || !strings.Contains(err.Error(), `"edits": [{"oldText"`) {
			t.Errorf("%s: error %v", name, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(b) != "one\n" {
		t.Errorf("a refused call changed the file: %q", b)
	}
}
