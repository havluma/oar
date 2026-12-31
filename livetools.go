package oar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Live tools are tools an agent (or a person) writes for itself while it
// works: one file per tool in a tools folder (Config.ToolDirs), read again
// at the start of every turn, so a tool written in one turn is offered at
// the next, with no build.
//
// A tool file is a markdown file (name.md) with front matter, then the
// command it runs:
//
//	---
//	name: word_count
//	description: Count the words of a file in the working folder.
//	parameters: {"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}
//	timeout: 60
//	---
//	wc -w "$ARG_PATH"
//
// The command runs as bash's commands do (the same shell, the working
// folder, the guard, the timeout and the output cut). Each parameter is
// in an environment variable ARG_<NAME> (upper case; a value that is not
// a string as JSON), the whole input as JSON on stdin, and TOOL_DIR is
// the folder of the tool file. Instead of a command, "script: name.sh"
// runs a script beside the file (sh or bash with the shell, ps1 with
// PowerShell, anything else as a program). parameters may go on over
// more lines; without it the tool takes no input. timeout is in seconds
// (default: bash's). needs names the programs it runs ("needs: jq, git").
//
// A tool travels: its folder may be copied to another machine. So it
// names no path of this machine (a drive, a home folder; the script is
// relative to the tool file): it uses variables ($HOME, $TOOL_DIR, or
// one the caller sets). A tool whose program (needs, or the script's
// shell) is not on this machine is skipped, as a broken file is: one
// line, never an error.

// LiveTool is one tool file of a tools folder.
type LiveTool struct {
	Name, Description string
	Parameters        json.RawMessage
	// Command is the command it runs, or Script the script (a path).
	Command, Script string
	// Needs are the programs it runs (besides the shell): a tool whose
	// program is not on this machine is skipped.
	Needs   []string
	Timeout time.Duration
	File    string // the tool file
}

// LiveSkip is a tool file that was skipped, and why.
type LiveSkip struct{ File, Why string }

func (s LiveSkip) String() string { return "skipped the tool " + s.File + ": " + s.Why }

// LiveExt ends the name of a tool file.
const LiveExt = ".md"

// toolName is a name the model APIs take.
var toolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// LoadLiveTools reads the tool files of dirs (a folder that is not there
// has none). A broken file is skipped, as is a tool whose name is taken
// (by a name in taken, the built-in tools, or a tool of an earlier
// folder or file): they come back in skipped, one each.
func LoadLiveTools(dirs, taken []string) (tools []LiveTool, skipped []LiveSkip) {
	seen := map[string]string{} // lower-case name: who has it
	for _, n := range taken {
		seen[strings.ToLower(n)] = "a built-in tool"
	}
	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		entries, err := os.ReadDir(d)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				skipped = append(skipped, LiveSkip{d, err.Error()})
			}
			continue
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), LiveExt) && !strings.EqualFold(e.Name(), "README.md") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, n := range names {
			file := filepath.Join(d, n)
			t, err := parseLiveTool(file)
			if err == nil {
				if who, ok := seen[strings.ToLower(t.Name)]; ok {
					err = fmt.Errorf("the name %s is taken by %s", t.Name, who)
				}
			}
			if err != nil {
				skipped = append(skipped, LiveSkip{file, err.Error()})
				continue
			}
			seen[strings.ToLower(t.Name)] = t.File
			tools = append(tools, t)
		}
	}
	return tools, skipped
}

// parseLiveTool reads one tool file.
func parseLiveTool(file string) (LiveTool, error) {
	t := LiveTool{File: file}
	if st, err := os.Stat(file); err != nil {
		return t, err
	} else if st.Size() > liveMax {
		return t, fmt.Errorf("it is %d KB; a tool file is at most %d KB", st.Size()>>10, liveMax>>10)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return t, err
	}
	s := strings.ReplaceAll(strings.TrimLeft(string(raw), "\ufeff"), "\r\n", "\n")
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return t, errors.New("it has no front matter (--- first)")
	}
	fm, body, ok := strings.Cut("\n"+rest, "\n---") // "\n": an empty front matter ends too
	if !ok {
		return t, errors.New("its front matter does not end (no closing ---)")
	}
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	} else {
		body = ""
	}
	t.Command = strings.TrimSpace(body)
	lines := strings.Split(fm, "\n")
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			return t, fmt.Errorf("line %q of its front matter is not key: value", strings.TrimSpace(l))
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "name":
			t.Name = strings.Trim(v, `"'`)
		case "description":
			t.Description = strings.Trim(v, `"'`)
		case "script":
			t.Script = strings.Trim(v, `"'`)
		case "needs":
			t.Needs = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
		case "timeout":
			n, err := strconv.ParseFloat(strings.TrimSuffix(v, "s"), 64)
			if err != nil || n <= 0 {
				return t, fmt.Errorf("timeout %q is not a number of seconds", v)
			}
			t.Timeout = time.Duration(n * float64(time.Second))
		case "parameters":
			// JSON, maybe over more lines: as many as it takes
			for !json.Valid([]byte(v)) && i+1 < len(lines) {
				i++
				v += "\n" + lines[i]
			}
			if !json.Valid([]byte(v)) {
				return t, errors.New("its parameters are not valid JSON")
			}
			t.Parameters = json.RawMessage(strings.TrimSpace(v))
		default:
			return t, fmt.Errorf("its front matter has an unknown key %q (name, description, parameters, script, needs, timeout)", k)
		}
	}
	switch {
	case t.Name == "":
		return t, errors.New("it has no name")
	case !toolName.MatchString(t.Name):
		return t, fmt.Errorf("the name %q is not a tool name (letters, digits, _ and -, at most 64)", t.Name)
	case strings.TrimSpace(t.Description) == "":
		return t, errors.New("it has no description")
	}
	if t.Parameters == nil {
		t.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	var p struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(t.Parameters, &p) != nil || p.Type != "object" {
		return t, errors.New(`its parameters are not a JSON schema of an object ({"type":"object",...})`)
	}
	if t.Script != "" {
		dir := filepath.Dir(file)
		if filepath.IsAbs(t.Script) || filepath.VolumeName(t.Script) != "" || strings.HasPrefix(t.Script, "/") || strings.HasPrefix(t.Script, `\`) {
			return t, fmt.Errorf("its script %s is an absolute path; name it relative to the tool file, so the tool works on any machine", t.Script)
		}
		sp := filepath.Clean(filepath.Join(dir, t.Script))
		if !within(dir, sp) {
			return t, fmt.Errorf("its script %s is not in its folder", t.Script)
		}
		if st, err := os.Stat(sp); err != nil || st.IsDir() {
			return t, fmt.Errorf("its script %s is not there", t.Script)
		}
		t.Script = sp
	} else if t.Command == "" {
		return t, errors.New("it has no command (after the front matter) and no script")
	}
	text := t.Command
	if t.Script != "" {
		b, err := os.ReadFile(t.Script)
		if err != nil {
			return t, fmt.Errorf("its script: %v", err)
		}
		text = string(b)
	}
	if p := machinePath(text); p != "" {
		return t, fmt.Errorf("it names %s, a path of this machine; use a variable ($HOME, $TOOL_DIR or another), so the tool works on any machine", p)
	}
	// a program it needs that is not here: skipped, not an error
	needs := append([]string{}, t.Needs...)
	if t.Script != "" {
		argv, err := scriptArgv(t.Script)
		if err != nil {
			return t, err
		}
		if argv[0] != t.Script {
			needs = append(needs, argv[0])
		}
	}
	for _, n := range needs {
		if _, err := exec.LookPath(n); err != nil {
			return t, fmt.Errorf("it needs %s, which is not on this machine", n)
		}
	}
	return t, nil
}

// liveMax is how large a tool file may be.
const liveMax = 64 << 10

// drivePath and homePath are absolute paths of one machine: a Windows
// drive, or a user's home folder.
var (
	drivePath = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])([a-z]:[\\/][^\s"';|&]*)`)
	homePath  = regexp.MustCompile(`(^|[\s"'=:(])((/home|/Users|/root)/[^\s"';|&]*)`)
)

// machinePath is the first absolute path of this machine (a drive, a home
// folder) that text names ("": none).
func machinePath(text string) string {
	for _, re := range []*regexp.Regexp{drivePath, homePath} {
		if m := re.FindStringSubmatch(text); m != nil {
			return m[2]
		}
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 3 {
		for _, h := range []string{home, filepath.ToSlash(home)} {
			if strings.Contains(text, h) {
				return h
			}
		}
	}
	return ""
}

// liveTools are the tools that run what the live tool files say, inside
// g with env.
type liveTools struct {
	dirs []string
	g    Guard
	env  []string
}

// load reads the folders: the tools, and a line for each file skipped
// (taken: the names of the tools there are already).
func (lt *liveTools) load(taken []string) ([]Tool, []LiveSkip) {
	defs, skipped := LoadLiveTools(lt.dirs, append(append([]string{}, taken...), builtinNames()...))
	out := make([]Tool, 0, len(defs))
	for _, d := range defs {
		out = append(out, lt.tool(d))
	}
	return out, skipped
}

// builtinNames are the names no live tool may take: the oar's own tools,
// keep and the read-only ones.
func builtinNames() []string {
	return append(append(append([]string{}, ToolNames...), keepName), ReadOnlyNames...)
}

// tool is the Tool of a live tool file.
func (lt *liveTools) tool(d LiveTool) Tool {
	return Tool{
		live: &d,
		Def:  ToolDef{Name: d.Name, Description: d.Description, InputSchema: d.Parameters},
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			return lt.run(ctx, d, input)
		},
	}
}

// run runs a live tool with input: the guard checks its command (or
// script) with the parameters in place, and every value given, the way it
// checks bash's commands.
func (lt *liveTools) run(ctx context.Context, d LiveTool, input json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(input))) == 0 {
		input = json.RawMessage("{}")
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(input, &args); err != nil {
		return "", fmt.Errorf("the tool's input is not valid: %v", err)
	}
	env := append(withoutKeys(lt.env), argEnv(d, args)...)
	g := lt.g
	g.Env = env
	if err := CheckLive(g, d, args); err != nil {
		return "", err
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = bashTimeout
	}
	argv := append(shell(), d.Command)
	if d.Script != "" {
		var err error
		if argv, err = scriptArgv(d.Script); err != nil {
			return "", err
		}
	}
	return runArgv(ctx, g.Root, env, argv, input, timeout)
}

// argEnv is a live tool's own env lines: TOOL_DIR, ARG_<NAME> (sorted).
func argEnv(d LiveTool, args map[string]json.RawMessage) []string {
	env := []string{"TOOL_DIR=" + filepath.Dir(d.File)}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := string(args[k])
		var s string
		if json.Unmarshal(args[k], &s) == nil {
			v = s
		}
		env = append(env, "ARG_"+envName(k)+"="+v)
	}
	return env
}

// CheckLive is why g (Env the tool's) refuses the live tool d on args: each
// string value and its command as commands, or its script (scriptCheck).
func CheckLive(g Guard, d LiveTool, args map[string]json.RawMessage) error {
	for _, v := range stringValues(args) {
		if why := g.Command(v); why != "" {
			return fmt.Errorf("%s (in the input of %s)", why, d.Name)
		}
	}
	if d.Script == "" {
		if why := g.Command(d.Command); why != "" {
			return errors.New(why)
		}
		return nil
	}
	text, err := os.ReadFile(d.Script)
	if err != nil {
		return fmt.Errorf("the script of %s: %v", d.Name, err)
	}
	if why := scriptCheck(g, string(text)); why != "" {
		return fmt.Errorf("%s (in the script %s)", why, d.Script)
	}
	return nil
}

// scriptCheck is why the guard refuses a script ("" when it may run): the
// script as a whole, and each line as a command of its own.
func scriptCheck(g Guard, text string) string {
	if why := g.Command(text); why != "" {
		return why
	}
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if why := g.Command(l); why != "" {
			return why
		}
	}
	return ""
}

// scriptArgv is how a script is run: sh and bash with the shell, ps1 with
// PowerShell, anything else as a program.
func scriptArgv(p string) ([]string, error) {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".sh", ".bash":
		sh := shell()
		if strings.EqualFold(filepath.Base(sh[0]), "cmd") {
			return nil, fmt.Errorf("%s needs bash, and there is none here (set OAR_SHELL)", p)
		}
		return []string{sh[0], p}, nil
	case ".ps1":
		ps := "powershell"
		if _, err := exec.LookPath("pwsh"); err == nil {
			ps = "pwsh"
		}
		return []string{ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", p}, nil
	case ".cmd", ".bat":
		return []string{"cmd", "/c", p}, nil
	}
	return []string{p}, nil
}

// envName is a parameter's name as a variable name: upper case, anything
// but letters, digits and _ as _.
func envName(k string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			return r
		}
		return '_'
	}, k)
}

// stringValues are the strings in args, nested ones too.
func stringValues(args map[string]json.RawMessage) []string {
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, raw := range args {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			walk(v)
		}
	}
	return out
}

// liveOffered reports whether a session of cfg gets live tools: it has
// tool folders and may run commands (bash is among its tools; never a
// read-only one).
func liveOffered(cfg Config) bool {
	return len(cfg.ToolDirs) > 0 && !cfg.ReadOnly && (cfg.Only == nil || slices.Contains(cfg.Only, "bash"))
}

// BuiltinToolNames are the names no live tool may take.
func BuiltinToolNames() []string { return builtinNames() }
