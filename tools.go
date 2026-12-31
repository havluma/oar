package oar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Tool is one of the oar's tools.
type Tool struct {
	Def ToolDef
	Run func(ctx context.Context, input json.RawMessage) (string, error)
	// See, when set, runs the tool instead of Run: its result may show
	// pictures too (the read tool on an image).
	See func(ctx context.Context, input json.RawMessage) (string, []Image, error)

	live *LiveTool // the tool file of a live tool: its check sees it
}

// Output limits: what a tool gives back to the model at most.
const (
	maxLines    = 2000
	maxBytes    = 50 << 10
	maxReadFile = 32 << 20 // read refuses larger files
)

// ToolNames are the oar's own tools, in the order they are offered
// (Config.Only picks among them).
var ToolNames = []string{"bash", "read", "edit", "write", "grep", "glob", "question"}

// Tools are the oar's tools for a turn: bash, read, edit and write inside
// the guard's folders, and question when ask is given. env is the
// environment bash runs with.
func Tools(g Guard, env []string, ask func(Question) (string, error)) []Tool {
	return tools(g, env, ask, "", nil)
}

// tools are Tools, with bash's commands run as jobs when jobs is given (a
// long one goes on away from the turn), and the question tool described by
// askHow ("": the default).
func tools(g Guard, env []string, ask func(Question) (string, error), askHow string, jobs *Jobs) []Tool {
	read := readTool(g)
	read.See = seeImage(g, read.Run)
	t := []Tool{bashTool(g, env, jobs), read, editTool(g), writeTool(g)}
	if ask != nil {
		t = append(t, questionTool(ask, askHow))
	}
	return t
}

// pick keeps the tools named in names, in their order; without bash,
// read's hints point at the tools there are.
func pick(t []Tool, names []string) []Tool {
	var out []Tool
	for _, x := range t {
		if slices.Contains(names, x.Def.Name) {
			out = append(out, x)
		}
	}
	if slices.Contains(names, "bash") {
		return out
	}
	ls, parts := "(read a file in it)", "with offset/limit"
	if slices.Contains(names, "glob") {
		ls = "(use glob)"
	}
	if slices.Contains(names, "grep") {
		parts += ", or grep"
	}
	hint := strings.NewReplacer("(use bash ls)", ls, "with bash (head, sed -n, grep)", parts)
	for i, x := range out {
		if x.Def.Name != "read" {
			continue
		}
		run := x.Run
		x.Run = func(ctx context.Context, input json.RawMessage) (string, error) {
			res, err := run(ctx, input)
			if err != nil {
				err = errors.New(hint.Replace(err.Error()))
			}
			return res, err
		}
		if see := x.See; see != nil {
			x.See = func(ctx context.Context, input json.RawMessage) (string, []Image, error) {
				res, img, err := see(ctx, input)
				if err != nil {
					err = errors.New(hint.Replace(err.Error()))
				}
				return res, img, err
			}
		}
		out[i] = x
	}
	return out
}

func schema(s string) json.RawMessage { return json.RawMessage(s) }

func decode(input json.RawMessage, v any) error {
	if err := json.Unmarshal(input, v); err != nil {
		return fmt.Errorf("the tool's input is not valid: %v", err)
	}
	return nil
}

// checkEditShape refuses a wrong call shape with one line naming the fault and the right shape
func checkEditShape(input json.RawMessage) error {
	const use = `; use {"path": p, "edits": [{"oldText": a, "newText": b}]}`
	var top map[string]json.RawMessage
	_ = json.Unmarshal(input, &top) // not an object: top stays empty, so edits is refused below
	for k := range top {
		if k != "path" && k != "edits" {
			return fmt.Errorf("edit: unknown key %q"+use, k)
		}
	}
	var es []map[string]json.RawMessage
	if json.Unmarshal(top["edits"], &es) != nil || len(es) == 0 {
		return errors.New("edit: edits must be a non-empty array of objects" + use)
	}
	for i, e := range es {
		for k := range e {
			if k != "oldText" && k != "newText" {
				return fmt.Errorf("edit %d: unknown key %q"+use, i+1, k)
			}
		}
		if _, ok := e["oldText"]; !ok {
			return fmt.Errorf("edit %d: no oldText"+use, i+1)
		}
		if _, ok := e["newText"]; !ok {
			return fmt.Errorf("edit %d: no newText (\"\" deletes oldText)"+use, i+1)
		}
	}
	return nil
}

func readTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "read", Description: "Read a text file (relative to the working folder), or look at a picture (png, jpg, gif, webp). Text is cut at 2000 lines or 50KB; use offset/limit for more.",
			InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"number","description":"line to start from (1-based)"},"limit":{"type":"number","description":"lines to read at most"}},"required":["path"]}`)},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Path          string
				Offset, Limit int
			}
			if err := decode(input, &in); err != nil {
				return "", err
			}
			p, err := g.Path(in.Path, false)
			if err != nil {
				return "", err
			}
			if info, err := os.Stat(p); err != nil {
				return "", err
			} else if info.IsDir() {
				return "", fmt.Errorf("%s is a folder (use bash ls)", in.Path)
			} else if info.Size() > maxReadFile {
				return "", fmt.Errorf("%s is %d MB; read parts of it with bash (head, sed -n, grep)", in.Path, info.Size()>>20)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			lines := strings.Split(string(b), "\n")
			from := max(in.Offset, 1) - 1
			if from >= len(lines) {
				return "", fmt.Errorf("%s has %d lines", in.Path, len(lines))
			}
			lines = lines[from:]
			if in.Limit > 0 && in.Limit < len(lines) {
				lines = lines[:in.Limit]
			}
			out, cut := head(lines)
			if cut > 0 {
				out += fmt.Sprintf("\n[cut: %d more lines; read on with offset %d]", cut, from+len(lines)-cut+1)
			}
			return out, nil
		},
	}
}

// head keeps the first lines within the limits; cut is how many were left.
func head(lines []string) (string, int) {
	var b strings.Builder
	for i, l := range lines {
		if i == 0 && len(l) > maxBytes { // one huge line (minified): its start
			return l[:runeStart(l, maxBytes)] + "\n[cut: the line goes on]", len(lines) - 1
		}
		if i >= maxLines || b.Len()+len(l)+1 > maxBytes {
			return b.String(), len(lines) - i
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String(), 0
}

// tail keeps the last part of s within the limits.
func tail(s string) string {
	cut := false
	if len(s) > maxBytes {
		s, cut = s[runeStart(s, len(s)-maxBytes):], true
	}
	if lines := strings.Split(s, "\n"); len(lines) > maxLines {
		s, cut = strings.Join(lines[len(lines)-maxLines:], "\n"), true
	}
	if cut {
		return "[cut: only the end is shown]\n" + s
	}
	return s
}

// runeStart is i, or the start of the character i falls in, so a cut
// never splits a character (every sign is carried whole).
func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

func writeTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "write", Description: "Write a file (create or overwrite; parent folders are made). Only inside the working folder.",
			InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`)},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Path    string
				Content *string
			}
			if err := decode(input, &in); err != nil {
				return "", err
			}
			if in.Content == nil {
				return "", errors.New(`write: no "content" key ("" empties the file); use {"path": p, "content": text}`)
			}
			p, err := g.Path(in.Path, true)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(p, []byte(*in.Content), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("wrote %d bytes to %s", len(*in.Content), in.Path), nil
		},
	}
}

func editTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "edit", Description: "Change a file by exact text replacement. Each oldText must match exactly one place in the file as it is now; the edits must not overlap.",
			InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"edits":{"type":"array","items":{"type":"object","properties":{"oldText":{"type":"string"},"newText":{"type":"string"}},"required":["oldText","newText"]}}},"required":["path","edits"]}`)},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Path  string
				Edits []struct {
					OldText string `json:"oldText"`
					NewText string `json:"newText"`
				}
			}
			if err := checkEditShape(input); err != nil {
				return "", err
			}
			if err := decode(input, &in); err != nil {
				return "", err
			}
			p, err := g.Path(in.Path, true)
			if err != nil {
				return "", err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			// matched as LF; a CRLF file is written back with CRLF
			crlf := bytes.Contains(b, []byte("\r\n"))
			lf := strings.NewReplacer("\r\n", "\n")
			s := lf.Replace(string(b))
			type span struct {
				at, end int
				with    string
			}
			var spans []span
			for i, e := range in.Edits {
				e.OldText, e.NewText = lf.Replace(e.OldText), lf.Replace(e.NewText)
				if e.OldText == "" {
					return "", fmt.Errorf("edit %d: oldText is empty", i+1)
				}
				switch n := strings.Count(s, e.OldText); n {
				case 0:
					return "", fmt.Errorf("edit %d: oldText is not in %s", i+1, in.Path)
				case 1:
				default:
					return "", fmt.Errorf("edit %d: oldText is in %s %d times; give more of it", i+1, in.Path, n)
				}
				at := strings.Index(s, e.OldText)
				for _, o := range spans {
					if at < o.end && o.at < at+len(e.OldText) {
						return "", fmt.Errorf("edit %d overlaps another", i+1)
					}
				}
				spans = append(spans, span{at, at + len(e.OldText), e.NewText})
			}
			// from the end, so each edit lands where its oldText was
			sort.Slice(spans, func(i, j int) bool { return spans[i].at > spans[j].at })
			for _, sp := range spans {
				s = s[:sp.at] + sp.with + s[sp.end:]
			}
			if crlf {
				s = strings.ReplaceAll(s, "\n", "\r\n")
			}
			if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("made %d edit(s) in %s", len(in.Edits), in.Path), nil
		},
	}
}

// bashTimeout is how long a command may run when it gives no timeout
// (short: a turn waits for it; a longer one passes timeout). A var for tests.
var bashTimeout = 120 * time.Second

// killedAfter says plainly that a command hit its timeout d.
func killedAfter(d time.Duration) string {
	return fmt.Sprintf("killed after %gs: timeout; pass timeout=N for longer", d.Seconds())
}

// shell is the shell commands run in: bash (on Windows Git Bash, not
// WSL's bash), else cmd on Windows and sh elsewhere. OAR_SHELL names
// another bash.
func shell() []string {
	if p := os.Getenv("OAR_SHELL"); p != "" {
		return []string{p, "-c"}
	}
	if runtime.GOOS == "windows" {
		if p := gitBash(); p != "" {
			return []string{p, "-c"}
		}
		return []string{"cmd", "/c"}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return []string{p, "-c"}
	}
	return []string{"sh", "-c"}
}

// gitBash finds Git for Windows' bash: beside git on the PATH, in the
// usual places, or a bash on the PATH that is not WSL's launcher
// (System32\bash.exe, which runs Linux, not this machine's folders).
func gitBash() string {
	var tries []string
	if g, err := exec.LookPath("git"); err == nil {
		// <Git>\cmd\git.exe, <Git>\bin\git.exe, <Git>\mingw64\bin\git.exe
		d := filepath.Dir(g)
		for _, up := range []string{"..", filepath.Join("..", "..")} {
			tries = append(tries, filepath.Join(d, up, "bin", "bash.exe"))
		}
	}
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"} {
		if v := os.Getenv(env); v != "" {
			tries = append(tries, filepath.Join(v, "Git", "bin", "bash.exe"))
		}
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		tries = append(tries, filepath.Join(v, "Programs", "Git", "bin", "bash.exe"))
	}
	for _, p := range tries {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return filepath.Clean(p)
		}
	}
	if p, err := exec.LookPath("bash"); err == nil && !strings.Contains(strings.ToLower(p), `\system32\`) && !strings.Contains(strings.ToLower(p), `\windowsapps\`) {
		return p
	}
	return ""
}

func bashTool(g Guard, env []string, jobs *Jobs) Tool {
	if env == nil {
		env = os.Environ()
	}
	env = append([]string{"PYTHONUTF8=1"}, env...) // python reads and prints UTF-8 (not cp1252); a set one wins
	if g.Env == nil {
		g.Env = env // the variables its commands see
	}
	return Tool{
		Def: ToolDef{Name: "bash", Description: "Run a shell command in the working folder. Output (stdout and stderr) is cut to its last 2000 lines or 50KB. timeout is in seconds (default 120; pass more for long commands).",
			InputSchema: schema(`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}`)},
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Command string
				Timeout float64
			}
			if err := decode(input, &in); err != nil {
				return "", err
			}
			if why := g.Command(in.Command); why != "" {
				return "", errors.New(why)
			}
			d := bashTimeout
			if in.Timeout > 0 {
				d = time.Duration(in.Timeout * float64(time.Second))
			}
			sh := shell()
			if jobs != nil {
				return bashJob(ctx, jobs, g.Root, env, sh, in.Command, d)
			}
			return runArgv(ctx, g.Root, env, append(sh, in.Command), nil, d)
		},
	}
}

// runArgv runs argv in dir with env (stdin from in, when given) for at
// most d, the way bash runs a command: its own process group, stopped
// with all it started, the end of its output kept, its exit code said.
func runArgv(ctx context.Context, dir string, env, argv []string, in []byte, d time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Dir, c.Env = dir, env
	if in != nil {
		c.Stdin = bytes.NewReader(in)
	}
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	detach(c) // its own process group: stopped with all it started
	c.Cancel = func() error { return killTree(c.Process.Pid) }
	c.WaitDelay = 2 * time.Second
	err := c.Start()
	if err == nil {
		contain(c)
		err = c.Wait()
		release(c.Process.Pid)
	}
	s := tail(out.String())
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return s, fmt.Errorf("%s\n[%s]", s, killedAfter(d))
	case err != nil:
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		return s, fmt.Errorf("%s\n[exit code %s]", s, strconv.Itoa(code))
	}
	if strings.TrimSpace(s) == "" {
		s = "(no output)"
	}
	return s, nil
}

// bashJob runs a command as a job: its result as bash gives it, or, when it
// runs longer than the jobs wait, a handle (it goes on away).
func bashJob(ctx context.Context, jobs *Jobs, dir string, env, sh []string, command string, d time.Duration) (string, error) {
	r, err := jobs.Run(ctx, Job{Tool: "bash", About: command, Argv: append(append([]string{}, sh...), command), Dir: dir, Env: env, Timeout: d}, "")
	if err != nil {
		return r.Output, err
	}
	if r.Away {
		return AwayText(r), nil
	}
	s := r.Output
	switch {
	case r.End.Error != "":
		return s, fmt.Errorf("%s\n[%s]", s, r.End.Error)
	case r.End.Code != 0:
		return s, fmt.Errorf("%s\n[exit code %d]", s, r.End.Code)
	}
	if strings.TrimSpace(s) == "" {
		s = "(no output)"
	}
	return s, nil
}

// AskDefault describes the question tool when Config.AskHow is empty.
const AskDefault = "Ask the user a decision your work needs; the answer is the tool's result. Always give your own suggestion as default."

func questionTool(ask func(Question) (string, error), how string) Tool {
	if strings.TrimSpace(how) == "" {
		how = AskDefault
	}
	return Tool{
		Def: ToolDef{Name: "question", Description: how,
			InputSchema: schema(`{"type":"object","properties":{"question":{"type":"string"},"why":{"type":"string","description":"why it matters"},"default":{"type":"string","description":"your own suggestion"},"urgency":{"type":"string","enum":["low","normal","high"]},"sure":{"type":"string","enum":["sure","unsure","dont_know"],"description":"how sure you are of your suggestion: unsure, or dont_know when you have none you trust; saying so is fine"}},"required":["question","why"]}`)},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct{ Question, Why, Default, Urgency, Sure string }
			if err := decode(input, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Question) == "" {
				return "", errors.New("no question given")
			}
			return ask(Question{Text: in.Question, Why: in.Why, Default: in.Default, Urgency: in.Urgency, Sure: in.Sure})
		},
	}
}
