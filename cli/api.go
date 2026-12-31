package cli

// What commands built on the oar (the vessel's: vessel run, talk, serve) use of it: its
// settings (config.json in the oar's folder), the oar.Config a run gets from them, and its chat.

import (
	"context"
	"io"
	"os"

	"github.com/havluma/oar"
)

// App is the oar's command with its streams and environment.
type App struct{ a *app }

// New is the oar's command with these streams and environment; client, when not nil, is the
// model every run talks to (tests).
func New(in io.Reader, out, errOut io.Writer, env func(string) string, environ []string, stdinIsTerminal bool, client oar.Model) *App {
	return &App{&app{in: in, out: out, errOut: errOut, env: env, environ: environ, stdinIsTerminal: stdinIsTerminal, client: client}}
}

// IsTerminal says whether f is a terminal (not a pipe or file).
func IsTerminal(f *os.File) bool { return isTerminal(f) }

// UsageError says the command was called wrong (exit code 2).
type UsageError = usageError

// Usage is a UsageError with msg.
func Usage(msg string) error { return usageError{msg} }

// RunOptions are what a run asks of the settings (as oar run's flags).
type RunOptions struct {
	Dir, Model, Tools, Auth, Thinking string
	Yes                               bool // allow the tools that change things
	MaxSteps, MaxTokens               int
}

// RunTools are the tools a run may name.
var RunTools = runTools

// Settings reads the oar's settings (none: the defaults).
func (x *App) Settings() (Settings, error) { return x.a.settings() }

// ConfigFile is where the settings are.
func (x *App) ConfigFile() string { return x.a.configFile() }

// Config is the oar.Config of a run with o and the settings s.
func (x *App) Config(o RunOptions, s Settings) (oar.Config, error) {
	return x.a.config(runOptions{dir: o.Dir, model: o.Model, tools: o.Tools, auth: o.Auth, thinking: o.Thinking, yes: o.Yes, maxSteps: o.MaxSteps, maxTokens: o.MaxTokens}, s)
}

// Chat is a person and an agent talking in a loop: the carrier's box on a terminal, plain
// lines anywhere else.
type Chat struct{ c *chat }

// NewChat is a chat with from answering; the box keeps its text in boxFile (in the oar's folder).
func (x *App) NewChat(from, boxFile string) *Chat { return &Chat{x.a.newChat(from, boxFile)} }

// Say shows what the agent said.
func (c *Chat) Say(text string) { c.c.say(text) }

// Note shows a line about the run (a tool call, an error).
func (c *Chat) Note(line string) { c.c.note(line) }

// Ask asks the person a question of the agent.
func (c *Chat) Ask(q oar.Question) (string, error) { return c.c.ask(q) }

// OnTerminal says whether a person is at the box (while Loop runs).
func (c *Chat) OnTerminal() bool { return c.c.ui != nil }

// Loop runs a turn for each message until the person ends; a turn that fails with the
// context still alive goes to onErr (nil: not said).
func (c *Chat) Loop(ctx context.Context, turn func(context.Context, string) error, onErr func(error)) error {
	return c.c.loop(ctx, turn, onErr)
}
