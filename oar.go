// Package oar is a small coding agent in Go: a tool loop that talks to
// Anthropic's Messages API or any OpenAI-compatible chat completions
// endpoint (streamed; OpenAI, Ollama, llama.cpp, OpenRouter ...) and works in one folder with the tools
// bash, read, edit, write, grep, glob and (when the caller can ask someone) question.
//
// It uses only Go's standard library. The command cmd/oar runs it from a
// shell; this package is for programs that drive it themselves.
//
// # Use
//
//		s, err := oar.Open(ctx, oar.Config{Dir: "/work", Model: "claude-sonnet-5-6", File: "/work/.conv.oar.jsonl"})
//		if err != nil { ... }          // it could not start: no API key, no folder, a model of another provider
//		answer, err := s.Turn(ctx, "Run the tests and fix what fails", add, func(e oar.Event) { ... })
//
//	  - Turn runs one turn: model calls and tools until the model is done. It
//	    returns the model's last text.
//	  - Its events (Event) stream to the callback as they happen: text as it
//	    comes, each tool call and its result, an added message arriving, a
//	    compaction.
//	  - Each Added message sent on add while the turn runs reaches the model
//	    before its next step (EventAdded says so); one that comes after the
//	    last answer starts another step.
//	  - Cancelling ctx stops the turn and the commands its tools run.
//	  - Compact shortens the conversation now (it also happens by itself as
//	    the context grows), keeping the task and every decision word for word.
//	  - Ask gets one answer to one prompt with its own system prompt, no tools
//	    and no conversation.
//
// With Config.Jobs, bash's commands run in runners of their own (Jobs,
// RunJob): one that runs longer than a minute goes on away from the turn,
// which gets a handle at once. RecallTool searches what an agent wrote down
// (markdown files and their git history) for short dated passages.
//
// The conversation is kept, when Config.File is set, as one JSON object per
// line, one line per event (Line); Open goes on from it.
//
// The tools refuse paths outside the folders Config allows, changes in the
// folders it protects and secrets files, and bash refuses a few commands
// outright (Guard, Guard.Command, Refuse). A turn stops at its step and
// token limits. Its requests are authorized by Credentials (Config.Auth,
// else the API key in ANTHROPIC_API_KEY): never another tool's login,
// and a Claude subscription only when the caller passes the oar's own
// login (Subscription).
package oar

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// EventType says what happened in a turn.
type EventType string

// The events of a turn, in the order they come.
const (
	EventMessageStart EventType = "message_start" // the model begins an answer
	EventText         EventType = "text"          // Text: a piece of the answer, as it streams
	EventThinking     EventType = "thinking"      // Text: a piece of the model's thinking, as it streams
	EventToolCall     EventType = "tool_call"     // Tool: the model begins a tool call (its arguments still stream)
	EventMessageEnd   EventType = "message_end"   // Stop: why it ended (end_turn, tool_use, max_tokens, error; retry: it broke off and begins again); Error
	EventToolStart    EventType = "tool_start"    // ID, Tool, Args: a tool runs
	EventToolEnd      EventType = "tool_end"      // ID, Tool, Text (its result), IsError
	EventAdded        EventType = "added"         // ID, Text: an added message reached the turn
	EventCompacted    EventType = "compacted"     // the conversation was replaced by its brief
)

// Event is one thing that happened in a turn (see the EventType constants
// for which fields are set).
type Event struct {
	Type    EventType
	Text    string
	Tool    string
	ID      string
	Args    json.RawMessage
	Stop    string
	Error   string
	IsError bool
}

// Added is a message added to a running turn (ID is the caller's, given
// back in EventAdded).
type Added struct {
	ID   string
	Text string
}

// Question is what the agent asks through its question tool.
type Question struct {
	Text, Why, Default, Urgency string // Urgency: low, normal or high, as the agent gave it
	// Sure is how sure the agent is of its suggestion: "" or sure,
	// unsure, dont_know (as it gave it).
	Sure string
}

// Config is what a session works with.
type Config struct {
	// Dir is the working folder: commands run in it, relative paths are in
	// it, and the tools refuse paths outside it.
	Dir string
	// WriteDirs are the folders the tools may change (nil: Dir); ReadDirs
	// more folders they may read.
	WriteDirs, ReadDirs []string
	// Protect, Allow and Secrets are the vessel's own lines, held by its
	// tools (see Guard): folders never changed (except a write folder
	// inside them and Allow), and files never read or changed.
	Protect, Allow, Secrets []string
	// Look are folders inside Protect the agent may look into (cd,
	// read-only git, reading), never change (Guard.Look); Trusted are
	// more commands that count as only looking there (Guard.Trusted).
	Look, Trusted []string
	// Program is the caller's command (Guard.Program): refusals name
	// its commands as the better way.
	Program string
	// Env is the environment of the commands it runs (nil: this
	// process's), without the model API keys (KeyEnvs) and the variables
	// MCP header values come from (MCPServer.Headers): no command sees
	// them; the Auth fallback reads ANTHROPIC_API_KEY from it.
	Env []string
	// Model is an Anthropic model id ("claude-sonnet-5-6"); "anthropic/"
	// before it and ":level" after it are taken off. Empty: DefaultModel.
	Model string
	// Thinking is how much the model thinks before it answers: off,
	// minimal, low, medium, high (xhigh is high); "model": the level
	// after the model (claude-opus-5:high), else none; "": none. Its thinking
	// streams as EventThinking and is kept in the conversation.
	Thinking string
	// Intro is who the agent is, the first line of the system prompt
	// (empty: "You are the oar, a coding agent.").
	Intro string
	// Checkpoint compacts the way a long conversation of many tasks
	// needs it: a structured checkpoint (goal, constraints
	// and preferences, progress, key decisions, next steps, critical
	// context) updated from the one before, with the latest turns kept
	// word for word. false: the brief of one task, its decisions word for
	// word.
	Checkpoint bool
	// Anchors is a file whose text every compaction keeps word for word,
	// first in the brief: the lines that must never be summarised away
	// (standing rules). At most
	// AnchorsMax of it is read, when the compaction happens.
	Anchors string
	// Marks is the file of the agent's marks: short texts it chose to
	// keep with its keep tool (a decision and its reason, a promise, an
	// open thread, a lesson), which every compaction keeps word for
	// word, after the anchors. Empty: next to File (MarksFile), or only
	// in memory without File. The keep tool is offered to every session
	// but a ReadOnly one, whatever Only says; NoKeep leaves it out.
	Marks  string
	NoKeep bool
	// Serial, when set, is asked before every tool call with its tool and
	// input: it may wait (a lock shared by several turns that run at once,
	// so two of them never change the same thing together) and gives back
	// what ends the hold when the call is done (nil: nothing to end).
	Serial func(tool string, input json.RawMessage) func()
	// Check is a check program's argv, run in Dir before every tool call
	// with {"tool","input","dir"} as JSON on stdin: exit 0 runs the
	// call, anything else (or no program, or 10 s gone) refuses it.
	// Empty: no check at all.
	Check []string
	// Tools are more tools besides the oar's own (the caller's).
	Tools []Tool
	// ToolDirs are folders of live tools (LoadLiveTools): read again at
	// the start of every turn, so a tool file written there is offered
	// from the next turn on. An earlier folder wins a name (give the most
	// specific first: a repo's own tools before shared ones); a built-in
	// name is never taken, and a broken file is skipped (a line in the
	// conversation file). Only a session that may run commands (bash)
	// gets them.
	ToolDirs []string
	// MCP are MCP servers (Streamable HTTP) whose tools are listed at the
	// start of a turn; a listing is kept in this process for an hour, for
	// every session with the same server and header values. Only a tool the server's Allow names and the
	// server marks readOnlyHint is offered, as <server>_<tool>. A server
	// that fails offers no tools and the turn goes on; a call that fails
	// is a one-line result.
	MCP []MCPServer
	// Only, when set, names which of the oar's own tools are offered
	// (bash, read, edit, write, grep, glob, question): e.g. read, grep
	// and glob for an agent that only looks. Tools are offered anyway.
	// Without ReadOnly only; nil: all of them (grep and glob with Search).
	Only []string
	// ReadOnly gives the agent only tools that look (ReadOnlyTools: read,
	// ls, grep, git log/status/diff) besides Tools: no bash, edit, write
	// or question, and every result cut at ToolMax. Its system prompt
	// is short: Intro, the folder, its tools and Guide (no skills, no
	// project context files). The prompt tells the model that every tool
	// only looks, so Tools must only look too (a small local model).
	ReadOnly bool
	// Search adds grep and glob to the oar's own tools (an agent that
	// works in a repo); with ReadOnly grep is there anyway.
	Search bool
	// ToolMax is, with ReadOnly, how many bytes one tool result holds at
	// most (0: ReadOnlyMax).
	ToolMax int
	// Jobs, when set, runs bash's commands in runners of their own: one
	// that runs longer than Jobs.After goes on away from the turn, which
	// gets a handle at once (the caller goes on while the work runs).
	Jobs *Jobs
	// Guide is a file of instructions for the work, Skills folders with a
	// SKILL.md each (listed for the agent to read when a task matches).
	Guide  string
	Skills []string
	// File keeps the conversation (Line per line); empty: none is kept.
	File string
	// Ask answers the question tool; nil: the tool is not offered.
	// AskHow describes the tool to the model: who answers and how (empty:
	// the user answers, and the answer is the tool's result).
	Ask    func(Question) (string, error)
	AskHow string
	// Client is the model to talk to; nil: Anthropic, with Key or else the
	// key APIKey finds.
	Client Model
	// Provider names whose model Client is ("" or "anthropic": Anthropic,
	// whose model ids ModelID reads; any other: Model is taken as it is,
	// e.g. "qwen3:8b" for Ollama).
	Provider string
	// Auth authorizes the requests to Anthropic (Client nil); nil: the
	// API key in ANTHROPIC_API_KEY (of Env).
	Auth Credentials
	// MaxSteps is how many model calls a turn makes at most (0: no limit);
	// MaxTokens how many tokens a turn may use in all, read and written,
	// cached or not (<= 0: no limit); at either limit
	// the turn stops cleanly (ErrLimit); CompactAt the
	// context size in tokens from which the conversation is compacted (0:
	// 150000; <0: never).
	MaxSteps, MaxTokens, CompactAt int
	// MaxAnswer is how many tokens one answer of Ask or of a branch's Say
	// may have, thinking not counted (0: DefaultMaxAnswer).
	MaxAnswer int
	// CacheTTL is how long Anthropic keeps the cached prompt (the system
	// prompt and the last message): "" the API's default (5 minutes),
	// "1h" an hour (its writes cost more). Client nil only.
	CacheTTL string
}

// DefaultMaxAnswer is how long an answer of Ask or of a branch may be
// when Config says nothing.
const DefaultMaxAnswer = 4000

func maxAnswer(cfg Config) int { return cmp.Or(cfg.MaxAnswer, DefaultMaxAnswer) }

// ErrLimit: the turn reached its step or token limit. It stopped cleanly:
// the model was asked, without tools, to say what is done and what is
// left, and that is the turn's answer (Turn returns it with this error).
var ErrLimit = errors.New("the turn reached its limit")

// Family is a model family the oar knows: its newest Anthropic model id
// and its list prices in dollars per million tokens, in and out (a cache
// write is a quarter more than the input price).
type Family struct {
	ID      string
	In, Out float64
	// CacheRead is the price of a cache read as a part of the input price
	// (0: a tenth).
	CacheRead float64
	// LongIn and LongOut are the prices of a call whose prompt (cache
	// reads and writes counted) is over Long tokens (0: the same prices).
	Long            int
	LongIn, LongOut float64
}

// Families is the one table of the model families: a new model is one
// line here. "anthropic:haiku" (or "anthropic/haiku") names its id.
var Families = map[string]Family{
	"haiku":  {ID: "claude-haiku-5-5", In: 0.10, Out: 0.50, Long: 100_000, LongIn: 0.50, LongOut: 2.50},
	"sonnet": {ID: "claude-sonnet-5-6", In: 2, Out: 10, CacheRead: 0.05},
	"opus":   {ID: "claude-opus-5-6", In: 4, Out: 20, CacheRead: 0.05},
}

// DefaultFamily is the family of the model when Config names none.
const DefaultFamily = "sonnet"

// DefaultModel is the model when Config names none.
var DefaultModel = Families[DefaultFamily].ID

// ModelAliases is the one table of model aliases: each family by its name,
// bare or after "anthropic:" or "anthropic/" ("opus", "anthropic:opus"), is
// the newest model of the family (Families). A vessel.toml's [needs] model
// may name one; settings may add their own (cli Settings.Aliases).
var ModelAliases = func() map[string]string {
	out := map[string]string{}
	for f, m := range Families {
		for _, a := range []string{f, "anthropic:" + f, "anthropic/" + f} {
			out[a] = "anthropic/" + m.ID
		}
	}
	return out
}()

// Alias is m with a model alias (ModelAliases) made its model id ("opus",
// "anthropic:opus:high" → "claude-opus-5-6:high"); anything else is m as it is.
func Alias(m string) string {
	m = strings.TrimSpace(m)
	name, level := m, ""
	if _, ok := ModelAliases[m]; !ok {
		if i := strings.LastIndex(m, ":"); i > 0 { // opus:high: a thinking level after the alias
			name, level = m[:i], m[i+1:]
		}
	}
	to, ok := ModelAliases[name]
	if !ok {
		return m
	}
	id := strings.TrimPrefix(to, "anthropic/")
	if level != "" {
		id += ":" + level
	}
	return id
}

// ModelID is the Anthropic model id of m: a family alias is resolved
// (Alias), "anthropic/" and ":level" are taken off; another provider is
// refused.
func ModelID(m string) (string, error) {
	m = Alias(m)
	if m == "" {
		m = DefaultModel
	}
	if p, rest, ok := strings.Cut(m, "/"); ok {
		if p != "anthropic" {
			return "", fmt.Errorf("the oar speaks to Anthropic's models only, not %s", p)
		}
		m = rest
	}
	m, _, _ = strings.Cut(m, ":")
	return m, nil
}

// modelID is the model id of cfg: an Anthropic id (ModelID), or for
// another provider the model as it is.
func modelID(cfg Config) (string, error) {
	if p := strings.TrimSpace(cfg.Provider); p != "" && p != "anthropic" {
		m := strings.TrimSpace(cfg.Model)
		if m == "" {
			return "", fmt.Errorf("no model for %s", p)
		}
		return m, nil
	}
	return ModelID(cfg.Model)
}

// envOf reads a variable from env (the last setting counts), or from the
// process when env is nil.
func envOf(env []string) func(string) string {
	if env == nil {
		return os.Getenv
	}
	return func(k string) string {
		v := ""
		for _, kv := range env {
			if name, val, ok := strings.Cut(kv, "="); ok && name == k {
				v = val
			}
		}
		return v
	}
}

// client is the model of cfg.
func client(ctx context.Context, cfg Config) (Model, error) {
	if cfg.Client != nil {
		return cfg.Client, nil
	}
	if p := strings.TrimSpace(cfg.Provider); p != "" && p != "anthropic" {
		return nil, fmt.Errorf("no client for %s", p)
	}
	env := envOf(cfg.Env)
	auth := cfg.Auth
	if auth == nil {
		auth = EnvKey("ANTHROPIC_API_KEY", env)
	}
	if err := hasCtx(ctx, auth); err != nil {
		if errors.Is(err, ErrNoCredentials) {
			return nil, fmt.Errorf("%w (looked in %s)", ErrNoKey, auth.Name())
		}
		return nil, err
	}
	return &Anthropic{Auth: auth, BaseURL: env("ANTHROPIC_BASE_URL"), Retries: 3, CacheTTL: cfg.CacheTTL}, nil
}

// NotStarted is an error from before anything was sent to the model (no
// key, no model): the caller may ask another.
type NotStarted struct{ Err error }

func (e *NotStarted) Error() string { return e.Err.Error() }
func (e *NotStarted) Unwrap() error { return e.Err }

// Session is one conversation of the oar in a folder.
type Session struct {
	l *loop
}

// Open starts a session, going on from its conversation file when there
// is one. An error means it did not start: nothing was sent to the model.
func Open(ctx context.Context, cfg Config) (*Session, error) {
	id, err := modelID(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Dir == "" {
		return nil, errors.New("the oar needs a working folder")
	}
	for _, n := range cfg.Only {
		if !slices.Contains(ToolNames, n) && n != keepName {
			return nil, fmt.Errorf("the oar has no tool %q (it has %s)", n, strings.Join(ToolNames, ", "))
		}
	}
	// os/exec resolves a relative argv[0] against Dir, which the vessel can write
	if len(cfg.Check) > 0 && !filepath.IsAbs(cfg.Check[0]) {
		return nil, fmt.Errorf("check program must be an absolute path: %s", cfg.Check[0])
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	m, err := client(ctx, cfg)
	if err != nil {
		return nil, err
	}
	l := &loop{Model: m, ModelID: id, System: System(cfg, dir), MaxSteps: cfg.MaxSteps, MaxTurnTokens: cfg.MaxTokens, CompactAt: cfg.CompactAt,
		Think: thinkingOf(cfg), Checkpoint: cfg.Checkpoint, Anchors: cfg.Anchors, Serial: cfg.Serial,
		Check: cfg.Check, Dir: dir, MCP: cfg.MCP, MCPEnv: cfg.Env}
	l.Marks = markStoreOf(cfg)
	l.Tools = configTools(cfg, dir, l.Marks)
	if liveOffered(cfg) {
		l.Live = &liveTools{dirs: cfg.ToolDirs, g: guardOf(cfg, dir), env: toolEnv(cfg)}
	}
	if cfg.File != "" {
		r, err := restore(cfg.File)
		if err != nil {
			return nil, err
		}
		l.Messages, l.Brief, l.Decisions = r.msgs, r.brief, r.decisions
		// a conversation of many turns, one process each: it may be time
		// to compact before the first call
		l.context = r.context
		l.Log = &Log{Path: cfg.File}
		if len(r.msgs) == 0 {
			_ = l.Log.Write(Line{At: time.Now(), Ev: "start", Model: id, Dir: dir})
		}
	}
	return &Session{l: l}, nil
}

// markStoreOf is where a session of cfg keeps its marks (nil: it has no
// keep tool).
func markStoreOf(cfg Config) *markStore {
	if cfg.ReadOnly || cfg.NoKeep || slices.ContainsFunc(cfg.Tools, func(t Tool) bool { return t.Def.Name == keepName }) {
		return nil // a tool of the caller's has its name: theirs wins
	}
	path := cfg.Marks
	if path == "" && cfg.File != "" {
		path = MarksFile(cfg.File)
	}
	return &markStore{path: path}
}

// configTools are the tools a session of cfg in dir gets: the oar's own
// (or only the read-only ones, Config.ReadOnly), keep over marks (when
// not nil) and cfg.Tools.
func configTools(cfg Config, dir string, marks *markStore) []Tool {
	g := guardOf(cfg, dir)
	if !cfg.ReadOnly {
		t := tools(g, toolEnv(cfg), cfg.Ask, cfg.AskHow, cfg.Jobs)
		if cfg.Search || slices.Contains(cfg.Only, "grep") || slices.Contains(cfg.Only, "glob") {
			t = append(t, grepTool(g), globTool(g))
		}
		if cfg.Only != nil {
			t = pick(t, cfg.Only)
		}
		if marks != nil {
			t = append(t, keepTool(marks))
		}
		return append(t, cfg.Tools...)
	}
	var out []Tool
	for _, t := range append(ReadOnlyTools(g), cfg.Tools...) {
		out = append(out, clipped(t, cmp.Or(cfg.ToolMax, ReadOnlyMax)))
	}
	return out
}

// guardOf is the guard of a session of cfg in dir.
func guardOf(cfg Config, dir string) Guard {
	return Guard{Root: dir, Write: cfg.WriteDirs, Read: append(slices.Clone(cfg.ReadDirs), cfg.Skills...), Protect: cfg.Protect, Allow: cfg.Allow, Secrets: cfg.Secrets, Look: cfg.Look, Trusted: cfg.Trusted, Program: cfg.Program}
}

// Turn runs one turn (see the package doc): prompt, then model calls and
// tools until the model is done, its events to on (nil: none), each message
// on add (nil: none) into the turn. Cancel ctx to stop it. It returns the
// model's last text.
func (s *Session) Turn(ctx context.Context, prompt string, add <-chan Added, on func(Event)) (string, error) {
	return s.l.turn(ctx, prompt, add, on)
}

// Compact replaces the conversation with its brief now: the task and the
// decisions word for word, and the model's own summary of the work.
func (s *Session) Compact(ctx context.Context) error {
	if s.l.Checkpoint { // a rest: only the last exchange stays word for word
		return compacting(ctx, func() error { return s.l.checkpoint(ctx, nil, restKeepTokens) })
	}
	return compacting(ctx, func() error { return s.l.compact(ctx, nil) })
}

// Usage is what this session's model calls used so far, and Cost what
// they cost (an estimate from list prices).
func (s *Session) Usage() Usage  { return s.l.Usage }
func (s *Session) Cost() float64 { return s.l.cost }

// Ask gets one answer to prompt with its own system prompt: no tools, no
// folder, no conversation (cfg's Model, Env, Client and MaxAnswer count).
func Ask(ctx context.Context, cfg Config, system, prompt string) (string, error) {
	id, err := modelID(cfg)
	if err != nil {
		return "", &NotStarted{err}
	}
	m, err := client(ctx, cfg)
	if err != nil {
		return "", &NotStarted{err}
	}
	res, err := m.Stream(ctx, Request{Model: id, System: system, MaxTokens: maxAnswer(cfg),
		Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: prompt}}}}}, nil)
	if err != nil {
		return "", err
	}
	text, _ := split(res.Message)
	return text, nil
}

// The conversation format: one JSON object per line, one line per event,
// with short plain keys, so a person reads it as it is.
//
//	{"at":"…","ev":"start","model":"claude-haiku-5-5","dir":"/work"}
//	{"at":"…","ev":"user","text":"Your chore: …"}
//	{"at":"…","ev":"assistant","text":"I run the tests.","calls":[{"id":"t1","tool":"bash","args":{"command":"go test ./..."}}],"stop":"tool_use"}
//	{"at":"…","ev":"result","id":"t1","tool":"bash","text":"ok"}
//	{"at":"…","ev":"added","text":"also check the docs"}
//	{"at":"…","ev":"usage","in":1200,"out":80,"cache_read":0,"cache_write":0,"cost":0.0016}
//	{"at":"…","ev":"compaction","summary":"…"}
type Line struct {
	At    time.Time `json:"at"`
	Ev    string    `json:"ev"` // start, user, added, assistant, result, usage, compaction, error, tools (a live tool file skipped)
	Text  string    `json:"text,omitempty"`
	Model string    `json:"model,omitempty"` // start, assistant
	Dir   string    `json:"dir,omitempty"`   // start
	// assistant
	Calls []Call `json:"calls,omitempty"`
	Stop  string `json:"stop,omitempty"` // end_turn, tool_use, max_tokens, error, stopped, limit
	// Thoughts are the model's thinking before its answer, with the
	// signatures the model needs to see them again
	Thoughts []Thought `json:"thoughts,omitempty"`
	// result
	ID    string `json:"id,omitempty"`
	Tool  string `json:"tool,omitempty"`
	Error bool   `json:"error,omitempty"`
	// Images are the pictures a result showed, by path (read again when
	// the conversation is restored)
	Images []string `json:"images,omitempty"`
	// usage
	In         int     `json:"in,omitempty"`
	Out        int     `json:"out,omitempty"`
	CacheRead  int     `json:"cache_read,omitempty"`
	CacheWrite int     `json:"cache_write,omitempty"`
	Cost       float64 `json:"cost,omitempty"`
	// compaction: the brief that replaced what came before, and how many
	// of the latest messages before it are kept after it, word for word
	Summary string `json:"summary,omitempty"`
	Keep    int    `json:"keep,omitempty"`
}

// Thought is a piece of the model's thinking: its text and signature, or
// (redacted) only its data.
type Thought struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"sig,omitempty"`
	Redacted  string `json:"redacted,omitempty"`
}

// ThinkingBudget is the thinking budget in tokens of a level (the
// common scale): minimal 1024, low 2048, medium 8192, high and xhigh
// 16384; off or anything else 0.
func ThinkingBudget(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "minimal":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high", "xhigh", "max":
		return 16384
	}
	return 0
}

// thinkingOf is the thinking budget of cfg: its Thinking, or the level
// after its model ("claude-opus-5:high") when Thinking is "model".
// Only Anthropic's models think here.
func thinkingOf(cfg Config) int {
	if p := strings.TrimSpace(cfg.Provider); p != "" && p != "anthropic" {
		return 0
	}
	level := strings.TrimSpace(cfg.Thinking)
	if level == "model" {
		_, level, _ = strings.Cut(Alias(cfg.Model), ":")
	}
	return ThinkingBudget(level)
}

// Call is a tool call of the assistant.
type Call struct {
	ID   string          `json:"id"`
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

// Ext ends the name of a conversation file.
const Ext = ".oar.jsonl"

// File is the conversation file of id in dir.
func File(dir, id string) string { return filepath.Join(dir, id+Ext) }
