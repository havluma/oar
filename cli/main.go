// Package cli is the oar's command (cmd/oar): it runs the oar, a small coding agent, from a shell: one turn
// with a prompt, or a short chat, in a folder, with the tools you allow.
//
//	oar login                      sign in with your Claude account (Pro/Max)
//	oar logout                     remove that login
//	oar status                     where the oar keeps its things, and what a run would use
//	oar run [flags] [prompt | -]   one turn (the prompt from the words, or stdin)
//	oar run --chat [flags]         a short chat: one turn per line you type
//	oar keep list [--json]         the marks the agent keeps for this folder
//	oar keep --drop id             let a mark go
//	oar tools [--tool-dir d]       the live tools (tool files in the tool folders) and where each came from
//
// See the README for the settings file (config.json in the oar's folder).
package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/havluma/oar"
)

// Main runs the oar's command with the process's arguments and gives its exit code.
func Main() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	a := &app{in: os.Stdin, out: os.Stdout, errOut: os.Stderr, env: os.Getenv, environ: os.Environ(), stdinIsTerminal: isTerminal(os.Stdin)}
	return a.main(ctx, os.Args[1:])
}

// app is one run of the command: its streams and environment (tests give
// their own, and a fake model).
type app struct {
	in          io.Reader
	out, errOut io.Writer
	env         func(string) string
	environ     []string
	// stdinIsTerminal: a person types on stdin (no prompt is piped in).
	stdinIsTerminal bool
	// client, when set, is the model every run talks to (tests).
	client oar.Model
}

const usage = `oar: a small coding agent.

Usage:
  oar login [--manual]            sign in with your Claude account (Pro/Max)
  oar logout                      remove the oar's Claude login
  oar status                      the oar's folder, settings and which credentials a run uses
  oar run [flags] [prompt | -]    one turn: the prompt from the words, or from stdin ("-" or piped)
  oar run --chat [flags]          a short chat: one turn per line you type (empty line or EOF ends)
  oar keep list [--json] [--dir d | --file f]
                                  the marks the agent keeps (in a folder's runs, or of a
                                  conversation file or marks file f)
  oar keep --drop id [--dir d | --file f]
                                  let a mark go
  oar tools [--json] [--tool-dir d]...
                                  the live tools and where each came from (and the files skipped)

Run flags:
  --model m        the model (default: the settings', else anthropic:` + oar.DefaultFamily + `);
                   provider/model for an OpenAI-compatible provider in the settings
  --tools list     the tools, comma-separated: read, grep, glob, bash, edit, write
                   (default: read,grep,glob, which only look)
  --yes            allow tools that change things (bash, edit, write)
  --dir d          the working folder (default: this one)
  --auth a         login or key (default: the settings', else ANTHROPIC_API_KEY when it is set,
                   else the oar's Claude login)
  --thinking l     off, minimal, low, medium or high
  --max-steps n    model calls per turn at most
  --max-tokens n   tokens per turn at most
  --tool-dir d     a folder of live tools (more than once for more; default: the settings'
                   tool_dirs); they are offered with bash, read again at every turn
  -v               show each tool call and which credentials are used (on stderr)

Credentials: an explicit --auth or "auth" setting wins; otherwise ANTHROPIC_API_KEY when it is
set, else the Claude login from "oar login".

The oar's folder is OAR_HOME, else "oar" in your config folder; it holds auth.json (the login)
and config.json (settings: model, auth, tools, thinking, max_steps, max_tokens, compact_at,
providers, tool_dirs).
`

// main runs the command with args and gives its exit code: 0 done, 1 it
// failed, 2 it was called wrong.
func (a *app) main(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(a.errOut, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "-h", "--help", "-help", "help":
		fmt.Fprint(a.out, usage)
		return 0
	case "login":
		err = a.login(ctx, args[1:])
	case "logout":
		err = a.logout(ctx, args[1:])
	case "status":
		err = a.status(args[1:])
	case "run":
		err = a.run(ctx, args[1:])
	case "keep":
		err = a.keep(args[1:])
	case "tools":
		err = a.liveTools(args[1:])
	default:
		err = usageError{fmt.Sprintf("unknown command %q", args[0])}
	}
	var u usageError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		fmt.Fprintln(a.errOut, "oar: stopped")
		return 130
	case errors.As(err, &u):
		fmt.Fprintf(a.errOut, "oar: %s (oar --help)\n", u.msg)
		return 2
	}
	fmt.Fprintln(a.errOut, "oar:", err)
	return 1
}

// usageError: the command was called wrong.
type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

// flags is a flag set that writes to the command's stderr and says what
// went wrong as a usageError.
func (a *app) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("oar "+name, flag.ContinueOnError)
	fs.SetOutput(a.errOut)
	return fs
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err.Error()}
	}
	return nil
}

// Settings are the command's settings (config.json in the oar's folder).
type Settings struct {
	Model     string   `json:"model,omitempty"`
	Auth      string   `json:"auth,omitempty"` // login or key; empty: the key when set, else the login
	Tools     []string `json:"tools,omitempty"`
	Thinking  string   `json:"thinking,omitempty"`
	MaxSteps  int      `json:"max_steps,omitempty"`
	MaxTokens int      `json:"max_tokens,omitempty"`
	CompactAt int      `json:"compact_at,omitempty"`
	// ToolDirs are folders of live tools (oar.Config.ToolDirs).
	ToolDirs []string `json:"tool_dirs,omitempty"`
	// Check is the argv of the check program (oar.Config.Check; argv[0] absolute).
	Check []string `json:"check,omitempty"`
	// MCP are MCP servers whose allowed read-only tools are offered
	// (oar.Config.MCP).
	MCP []oar.MCPServer `json:"mcp,omitempty"`
	// Providers and Aliases add to or override the built-in ones
	// (oar.Providers, oar.ModelAliases): a model is "provider/model" or an alias.
	Providers map[string]oar.Provider `json:"providers,omitempty"`
	Aliases   map[string]string       `json:"aliases,omitempty"`
}

// configFile is where the settings are.
func (a *app) configFile() string { return filepath.Join(oar.Home(a.env), "config.json") }

// settings reads the settings file (none: the defaults). A field it does
// not know is an error, so a typo is not silently ignored.
func (a *app) settings() (Settings, error) {
	var s Settings
	b, err := os.ReadFile(a.configFile())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	d := json.NewDecoder(strings.NewReader(strings.TrimPrefix(string(b), "\uFEFF")))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return s, fmt.Errorf("the settings in %s: %w", a.configFile(), err)
	}
	return s, nil
}

func (a *app) login(ctx context.Context, args []string) error {
	fs := a.flags("login")
	manual := fs.Bool("manual", false, "no browser here: sign in anywhere and paste the code")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageError{"login takes no arguments"}
	}
	err := oar.Login(ctx, oar.LoginOptions{Env: a.env, Out: a.errOut, In: a.in, Open: openBrowser, Manual: *manual})
	if err != nil {
		return err
	}
	fmt.Fprintln(a.out, "Signed in; the login is in", oar.AuthFile(a.env))
	return nil
}

func (a *app) logout(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return usageError{"logout takes no arguments"}
	}
	had, err := oar.Logout(ctx, oar.AuthFile(a.env))
	if err != nil {
		return err
	}
	if had {
		fmt.Fprintln(a.out, "Signed out.")
	} else {
		fmt.Fprintln(a.out, "There was no login.")
	}
	return nil
}

func (a *app) status(args []string) error {
	if len(args) > 0 {
		return usageError{"status takes no arguments"}
	}
	s, err := a.settings()
	if err != nil {
		return err
	}
	cfgNote := ""
	if _, err := os.Stat(a.configFile()); err != nil {
		cfgNote = " (none: the defaults)"
	}
	fmt.Fprintf(a.out, "folder:   %s\n", oar.Home(a.env))
	fmt.Fprintf(a.out, "settings: %s%s\n", a.configFile(), cfgNote)
	fmt.Fprintf(a.out, "model:    %s\n", cmp.Or(s.Model, oar.DefaultModel))
	fmt.Fprintf(a.out, "auth:     %s\n", authLabel(s.Auth))
	c, err := oar.OwnAuth(s.Auth, a.env)
	if err != nil {
		return err
	}
	if w := oar.Which(c); w != "" {
		fmt.Fprintf(a.out, "uses:     %s\n", w)
	} else {
		fmt.Fprintln(a.out, "uses:     nothing yet: run \"oar login\", or set ANTHROPIC_API_KEY")
	}
	if exp := oar.LoginExpires(oar.AuthFile(a.env)); !exp.IsZero() {
		fmt.Fprintf(a.out, "login:    in %s (its token runs to %s and is refreshed by itself)\n", oar.AuthFile(a.env), exp.Format(time.DateTime))
	} else {
		fmt.Fprintln(a.out, "login:    none")
	}
	return nil
}

// authLabel says the auth choice for people.
func authLabel(choice string) string {
	if strings.TrimSpace(choice) == "" || choice == "auto" {
		return "auto (ANTHROPIC_API_KEY when it is set, else the Claude login)"
	}
	return choice
}

// The tools a run may name, and those that change things (--yes).
var (
	runTools      = []string{"read", "grep", "glob", "bash", "edit", "write"}
	changingTools = []string{"bash", "edit", "write"}
	defaultTools  = []string{"read", "grep", "glob"}
)

// toolList reads a --tools list (or the settings'): known names only,
// changing ones only with yes.
func toolList(list []string, yes bool) ([]string, error) {
	out := []string{}
	for _, t := range list {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || slices.Contains(out, t) {
			continue
		}
		if !slices.Contains(runTools, t) {
			return nil, usageError{fmt.Sprintf("unknown tool %q (the tools are %s)", t, strings.Join(runTools, ", "))}
		}
		if slices.Contains(changingTools, t) && !yes {
			return nil, usageError{fmt.Sprintf("%s changes things: add --yes to allow it", t)}
		}
		out = append(out, t)
	}
	return out, nil
}

// runOptions are a run's flags.
type runOptions struct {
	model, tools, dir, auth, thinking string
	yes, chat, verbose                bool
	maxSteps, maxTokens               int
	toolDirs, check                   []string
	prompt                            string
}

func (a *app) parseRun(args []string) (runOptions, error) {
	var o runOptions
	fs := a.flags("run")
	fs.StringVar(&o.model, "model", "", "the model")
	fs.StringVar(&o.tools, "tools", "", "the tools, comma-separated")
	fs.BoolVar(&o.yes, "yes", false, "allow tools that change things")
	fs.BoolVar(&o.chat, "chat", false, "a short chat")
	fs.StringVar(&o.dir, "dir", ".", "the working folder")
	fs.StringVar(&o.auth, "auth", "", "login or key")
	fs.StringVar(&o.thinking, "thinking", "", "off, minimal, low, medium or high")
	fs.IntVar(&o.maxSteps, "max-steps", 0, "model calls per turn at most")
	fs.IntVar(&o.maxTokens, "max-tokens", 0, "tokens per turn at most")
	fs.BoolVar(&o.verbose, "v", false, "show tool calls and credentials")
	fs.Func("tool-dir", "a folder of live tools (more than once for more)", func(d string) error {
		o.toolDirs = append(o.toolDirs, d)
		return nil
	})
	fs.Func("check", "a word of the check program run before every tool call (more than once for more)", func(w string) error {
		o.check = append(o.check, w)
		return nil
	})
	if err := parse(fs, args); err != nil {
		return o, err
	}
	rest := fs.Args()
	switch {
	case o.chat && len(rest) > 0:
		return o, usageError{"--chat reads its prompts from stdin: give no prompt"}
	case len(rest) == 1 && rest[0] == "-", len(rest) == 0 && !o.chat && !a.stdinIsTerminal:
		b, err := io.ReadAll(a.in)
		if err != nil {
			return o, err
		}
		o.prompt = string(b)
	default:
		o.prompt = strings.Join(rest, " ")
	}
	if !o.chat && strings.TrimSpace(o.prompt) == "" {
		return o, usageError{"no prompt: give it as words, or on stdin"}
	}
	return o, nil
}

// config is the oar.Config of a run with o and the settings s.
func (a *app) config(o runOptions, s Settings) (oar.Config, error) {
	list := s.Tools
	if o.tools != "" {
		list = strings.Split(o.tools, ",")
	}
	if list == nil {
		list = defaultTools
	}
	tools, err := toolList(list, o.yes)
	if err != nil {
		return oar.Config{}, err
	}
	dir, err := filepath.Abs(o.dir)
	if err != nil {
		return oar.Config{}, err
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return oar.Config{}, usageError{fmt.Sprintf("--dir %s is not a folder", o.dir)}
	}
	cfg := oar.Config{
		Dir: dir, Model: cmp.Or(o.model, s.Model), Thinking: cmp.Or(o.thinking, s.Thinking),
		Only: tools, MaxSteps: cmp.Or(o.maxSteps, s.MaxSteps), MaxTokens: cmp.Or(o.maxTokens, s.MaxTokens), CompactAt: s.CompactAt,
		// the tools never read or change the oar's own folder (its login)
		Secrets: []string{oar.Home(a.env)},
		Client:  a.client,
		// what the agent marks to keep: per working folder, in the oar's folder
		Marks:    a.marksFile(dir),
		ToolDirs: toolDirs(o.toolDirs, s.ToolDirs),
		Check:    checkArgv(o.check, s.Check),
		MCP:      s.MCP,
	}
	var hide []string // key variables the commands never see
	name, prov, model, err := oar.Ref(cfg.Model, s.Providers, s.Aliases)
	if err != nil {
		return oar.Config{}, usageError{fmt.Sprintf("%v (settings: %s)", err, a.configFile())}
	}
	if prov.KeyEnv != "" {
		hide = append(hide, prov.KeyEnv)
	}
	res := oar.Config{Model: model}
	if name != "anthropic" || prov.URL != "" {
		res.Provider = name
	}
	if cfg.Client == nil {
		if res, err = oar.Resolve(cfg.Model, s.Providers, s.Aliases, a.env); err != nil {
			return oar.Config{}, err
		}
		cfg.Client = res.Client
	}
	cfg.Provider, cfg.Model = res.Provider, res.Model
	if cfg.Provider == "" {
		cfg.Auth, err = oar.OwnAuth(cmp.Or(o.auth, s.Auth), a.env)
		if err != nil {
			return oar.Config{}, usageError{err.Error()}
		}
	}
	for _, kv := range oar.WithoutKeys(a.environ) {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(hide, func(h string) bool { return strings.EqualFold(h, name) }) {
			cfg.Env = append(cfg.Env, kv)
		}
	}
	if cfg.Env == nil {
		cfg.Env = []string{}
	}
	return cfg, nil
}

func (a *app) run(ctx context.Context, args []string) error {
	o, err := a.parseRun(args)
	if err != nil {
		return err
	}
	s, err := a.settings()
	if err != nil {
		return err
	}
	cfg, err := a.config(o, s)
	if err != nil {
		return err
	}
	var c *chat
	if o.chat {
		c = a.newChat("oar", "chat-box.json")
		cfg.Ask = c.ask
		cfg.Only = append(cfg.Only, "question")
	}
	if o.verbose && cfg.Auth != nil {
		fmt.Fprintln(a.errOut, "auth:", cmp.Or(oar.Which(cfg.Auth), "none"))
	}
	sess, err := oar.Open(ctx, cfg)
	if err != nil {
		if errors.Is(err, oar.ErrNoKey) {
			return fmt.Errorf("%w: run \"oar login\", or set ANTHROPIC_API_KEY", err)
		}
		return err
	}
	say, note := func(s string) { fmt.Fprintln(a.out, s) }, func(s string) { fmt.Fprintln(a.errOut, s) }
	if c != nil {
		say, note = c.say, c.note
	}
	on := func(e oar.Event) {
		if o.verbose && e.Type == oar.EventToolStart {
			note(fmt.Sprintf("· %s %s", e.Tool, oneLine(string(e.Args), 120)))
		}
	}
	turn := func(ctx context.Context, prompt string) error {
		answer, err := sess.Turn(ctx, prompt, nil, on)
		if strings.TrimSpace(answer) != "" {
			say(strings.TrimSpace(answer))
		}
		return err
	}
	if !o.chat {
		return turn(ctx, o.prompt)
	}
	return c.loop(ctx, turn, func(err error) { note("oar: " + err.Error()) })
}

// marksFile is where the runs in dir keep their marks: in the oar's
// folder, a file per working folder.
func (a *app) marksFile(dir string) string {
	key := filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	sum := sha256.Sum256([]byte(key))
	name := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r == '.' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, filepath.Base(dir))
	return filepath.Join(oar.Home(a.env), "keep", name+"-"+hex.EncodeToString(sum[:4])+oar.MarksExt)
}

// keep lists the marks the agent keeps (oar keep list), or lets some go
// (oar keep --drop id).
func (a *app) keep(args []string) error {
	list := len(args) > 0 && args[0] == "list"
	if list {
		args = args[1:]
	}
	fs := a.flags("keep")
	asJSON := fs.Bool("json", false, "as JSON")
	dir := fs.String("dir", ".", "the working folder whose runs kept them")
	file := fs.String("file", "", "a conversation file (its marks are next to it) or a marks file")
	var drop []string
	fs.Func("drop", "the id of a mark to let go (more than once for more)", func(id string) error {
		drop = append(drop, strings.FieldsFunc(id, func(r rune) bool { return r == ',' || r == ' ' })...)
		return nil
	})
	if err := parse(fs, args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return usageError{"keep takes no arguments: oar keep list, or oar keep --drop id"}
	case list == (len(drop) > 0):
		return usageError{"keep takes list or --drop: oar keep list [--json], or oar keep --drop id"}
	}
	path := *file
	switch {
	case path == "":
		d, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		path = a.marksFile(d)
	case !strings.HasSuffix(path, oar.MarksExt):
		path = oar.MarksFile(path)
	}
	if len(drop) > 0 {
		dropped, missing, err := oar.DropMarks(path, drop)
		if err != nil {
			return err
		}
		if len(dropped) > 0 {
			fmt.Fprintln(a.out, "Dropped "+strings.Join(dropped, ", ")+".")
		}
		if len(missing) > 0 {
			return fmt.Errorf("no mark %s (gone already, or never kept)", strings.Join(missing, ", "))
		}
		return nil
	}
	ms, err := oar.Marks(path, time.Now())
	if err != nil {
		return err
	}
	if *asJSON {
		if ms == nil {
			ms = []oar.Mark{}
		}
		e := json.NewEncoder(a.out)
		e.SetIndent("", "  ")
		return e.Encode(ms)
	}
	if len(ms) == 0 {
		fmt.Fprintln(a.out, "No marks.")
		return nil
	}
	for _, m := range ms {
		until := ""
		if !m.Until.IsZero() {
			until = "  until " + m.Until.Local().Format("2006-01-02 15:04")
		}
		text := strings.ReplaceAll(m.Text, "\n", "\n    ")
		fmt.Fprintln(a.out, m.ID+"  "+fmt.Sprintf("%-8s", m.Kind)+"  "+m.At.Local().Format("2006-01-02 15:04")+until)
		fmt.Fprintln(a.out, "    "+text)
	}
	fmt.Fprintf(a.out, "%d marks, %d of %d bytes.", len(ms), oar.MarksSize(ms), oar.MarksMax)
	fmt.Fprintln(a.out)
	return nil
}

// oneLine is s on one line, at most n bytes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		cut := n
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// isTerminal: f is a terminal (not a pipe or file).
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// openBrowser opens url in the browser.
func openBrowser(url string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		c = exec.Command("open", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	return c.Start()
}

// checkArgv is the check program: the flags' words, else the settings'.
func checkArgv(flags, settings []string) []string {
	if len(flags) > 0 {
		return flags
	}
	return settings
}

// toolDirs are the folders of live tools: the flags', else the settings',
// as absolute paths (~ is the home folder).
func toolDirs(flags, settings []string) []string {
	dirs := flags
	if len(dirs) == 0 {
		dirs = settings
	}
	var out []string
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if d == "~" || strings.HasPrefix(d, "~/") || strings.HasPrefix(d, `~\`) {
			if home, err := os.UserHomeDir(); err == nil {
				d = filepath.Join(home, d[1:])
			}
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		out = append(out, d)
	}
	return out
}

// liveTools lists the live tools of the tool folders and where each came
// from, and the files skipped and why (oar tools).
func (a *app) liveTools(args []string) error {
	fs := a.flags("tools")
	asJSON := fs.Bool("json", false, "as JSON")
	var flagDirs []string
	fs.Func("tool-dir", "a folder of live tools (more than once for more)", func(d string) error {
		flagDirs = append(flagDirs, d)
		return nil
	})
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageError{"tools takes no arguments: oar tools [--json] [--tool-dir d]"}
	}
	var dirs []string
	if len(flagDirs) == 0 {
		s, err := a.settings()
		if err != nil {
			return err
		}
		dirs = toolDirs(nil, s.ToolDirs)
	} else {
		dirs = toolDirs(flagDirs, nil)
	}
	tools, skipped := oar.LoadLiveTools(dirs, oar.BuiltinToolNames())
	if *asJSON {
		type tool struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			File        string          `json:"file"`
			Script      string          `json:"script,omitempty"`
		}
		type skip struct {
			File string `json:"file"`
			Why  string `json:"why"`
		}
		out := struct {
			Dirs    []string `json:"dirs"`
			Tools   []tool   `json:"tools"`
			Skipped []skip   `json:"skipped"`
		}{Dirs: dirs, Tools: []tool{}, Skipped: []skip{}}
		if out.Dirs == nil {
			out.Dirs = []string{}
		}
		for _, t := range tools {
			out.Tools = append(out.Tools, tool{t.Name, t.Description, t.Parameters, t.File, t.Script})
		}
		for _, s := range skipped {
			out.Skipped = append(out.Skipped, skip{s.File, s.Why})
		}
		e := json.NewEncoder(a.out)
		e.SetIndent("", "  ")
		return e.Encode(out)
	}
	if len(dirs) == 0 {
		fmt.Fprintf(a.out, "No tool folders: give --tool-dir, or tool_dirs in %s.\n", a.configFile())
		return nil
	}
	if len(tools) == 0 {
		fmt.Fprintln(a.out, "No live tools in "+strings.Join(dirs, ", ")+".")
	}
	for _, t := range tools {
		fmt.Fprintf(a.out, "%s  %s\n    %s\n", t.Name, oneLine(t.Description, 100), t.File)
	}
	for _, s := range skipped {
		fmt.Fprintln(a.out, "skipped: "+s.File+": "+s.Why)
	}
	return nil
}
