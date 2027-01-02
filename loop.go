package oar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// loop is one conversation of the oar: the model, its tools and what was
// said so far (Session is its public face).
type loop struct {
	Model   Model
	ModelID string
	System  string
	Tools   []Tool
	// Live, when set, reads the live tools at the start of every turn;
	// live holds those of the turn that runs (offered after Tools).
	Live *liveTools
	live []Tool
	// MCP are the servers whose tools are offered, listed at the start of
	// a turn or kept from an earlier one (Config.MCP); mcp holds those of the turn that runs. MCPEnv
	// is the session's Config.Env, read first for their header values.
	MCP      []MCPServer
	MCPEnv   []string
	mcp      []Tool
	Messages []Message
	Log      *Log // nil: nothing is kept
	// Serial, when set, is asked before every tool call (Config.Serial).
	Serial func(tool string, input json.RawMessage) func()
	// Check, when set, is run in Dir before every tool call (Config.Check).
	Check []string
	Dir   string
	// MaxSteps is how many model calls one turn makes at most (0: no limit).
	MaxSteps int
	// MaxTurnTokens is how many tokens one turn may use in all (<= 0: no
	// limit; a limit exists only when the caller sets one).
	MaxTurnTokens int
	// CompactAt is the context size (tokens) from which the conversation
	// is compacted before the next step (0: 150000; <0: never).
	CompactAt int
	MaxTokens int // per answer (0: 16000), thinking not counted
	// Think is the thinking budget per answer in tokens (0: no thinking).
	Think int
	// Checkpoint compacts into a structured checkpoint and keeps the
	// latest turns (Config.Checkpoint).
	Checkpoint bool
	// Anchors is the file every compaction keeps word for word
	// (Config.Anchors).
	Anchors string
	// Marks are what the agent chose to keep (its keep tool): every
	// compaction keeps the live ones word for word, after the anchors
	// (nil: none).
	Marks *markStore

	// Brief is the task as given and the decisions taken on the way
	// (questions answered, messages added): compaction keeps them word
	// for word.
	Brief     string
	Decisions []string

	Usage   Usage   // all calls of this loop
	cost    float64 // what they cost, each call priced on its own (Cost)
	context int     // tokens sent with the latest call
	prompt  string  // the prompt of the turn that runs
	now     func() time.Time
	on      func(Event) // where the turn's events go (nil: nowhere)
}

// turn runs one turn: prompt, then model calls and tools until the model
// is done, its events to on; each message on add reaches the turn before
// its next step. It returns the model's last text.
func (l *loop) turn(ctx context.Context, prompt string, add <-chan Added, on func(Event)) (string, error) {
	l.on = on
	defer func() { l.on = nil }()
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("no prompt")
	}
	if l.Brief == "" {
		l.Brief = prompt
	}
	l.prompt = prompt
	l.loadLive()
	l.loadMCP(ctx)
	if l.Checkpoint && l.shouldCompact() {
		// between turns: the conversation so far becomes its checkpoint,
		// the latest turns stay as they were, and the prompt comes after
		if err := compacting(ctx, func() error { return l.checkpoint(ctx, nil, keepTokens) }); err == nil {
			l.emit(Event{Type: EventCompacted})
		}
	}
	l.log(Line{Ev: "user", Text: prompt})
	trace(ctx, Trace{Ev: "turn"}) // the conversation has the turn's message
	pending := []Block{{Type: "text", Text: prompt}}
	steps := l.MaxSteps       // <= 0: no step limit
	budget := l.MaxTurnTokens // <= 0: no token limit
	used := l.Usage.total()
	final := ""
	for step := 0; ; step++ {
		pending = l.takeAdded(add, pending)
		if len(pending) == 0 {
			return final, nil
		}
		why := ""
		if steps > 0 && step >= steps {
			why = fmt.Sprintf("%d steps (the limit)", steps)
		} else if n := l.Usage.total() - used; budget > 0 && n >= budget {
			why = fmt.Sprintf("%s tokens (the limit is %s)", Tokens(n), Tokens(budget))
		}
		if why != "" {
			return l.wrapUp(ctx, pending, why, final)
		}
		if err := ctx.Err(); err != nil {
			// the results of tools that ran stay: their calls must be answered
			l.Messages = appendUser(l.Messages, results(pending))
			l.log(Line{Ev: "assistant", Stop: "stopped"})
			return final, err
		}
		if l.shouldCompact() {
			if err := compacting(ctx, func() error { return l.compact(ctx, pending) }); err == nil {
				pending = nil
				l.emit(Event{Type: EventCompacted})
			}
		}
		l.Messages = appendUser(l.Messages, pending)
		pending = nil
		res, err := l.call(ctx)
		if err != nil {
			l.log(Line{Ev: "error", Text: err.Error()})
			l.emit(Event{Type: EventMessageEnd, Stop: "error", Error: err.Error()})
			return final, err
		}
		msg, badInput := objectInputs(res.Message)
		res.Message = msg
		if len(res.Message.Content) > 0 { // the API refuses an empty message
			l.Messages = append(l.Messages, res.Message)
		}
		text, calls := split(res.Message)
		if strings.TrimSpace(text) != "" {
			final = strings.TrimSpace(text)
		}
		line := Line{Ev: "assistant", Text: text, Model: l.ModelID, Stop: res.StopReason, Thoughts: thoughts(res.Message)}
		for _, c := range calls {
			line.Calls = append(line.Calls, Call{ID: c.ID, Tool: c.Name, Args: c.Input})
		}
		l.log(line)
		l.logUsage(res.Usage)
		for _, c := range calls {
			pending = append(pending, l.run(ctx, c, badInput[c.ID]))
		}
		if len(calls) == 0 && res.StopReason == "max_tokens" {
			goOn := "Your answer was cut off at the length limit; go on."
			l.log(Line{Ev: "user", Text: goOn}) // so the conversation file holds what was sent
			pending = append(pending, Block{Type: "text", Text: goOn})
		}
	}
}

// loadLive reads the live tools for the turn that begins; a file skipped
// is one line in the conversation file, and never stops the turn.
func (l *loop) loadLive() {
	if l.Live == nil {
		return
	}
	taken := make([]string, len(l.Tools))
	for i, t := range l.Tools {
		taken[i] = t.Def.Name
	}
	var skipped []LiveSkip
	l.live, skipped = l.Live.load(taken)
	for _, s := range skipped {
		l.log(Line{Ev: "tools", Text: s.String()})
	}
}

// loadMCP gets the MCP tools for the turn that begins; a server that
// fails is one line in the conversation file, and never stops the turn.
func (l *loop) loadMCP(ctx context.Context) {
	if len(l.MCP) == 0 {
		return
	}
	l.mcp = nil
	var taken []string
	for _, t := range l.offered() {
		taken = append(taken, t.Def.Name)
	}
	l.mcp = mcpTools(ctx, l.MCP, l.MCPEnv, taken, func(s string) { l.log(Line{Ev: "tools", Text: s}) })
}

// offered are the tools of this turn: the session's, the live ones, then
// the MCP ones.
func (l *loop) offered() []Tool {
	if len(l.live) == 0 && len(l.mcp) == 0 {
		return l.Tools
	}
	return append(append(append([]Tool{}, l.Tools...), l.live...), l.mcp...)
}

// wrapUp ends a turn that reached its limit cleanly: the results it was
// about to send go with one last request, to call no more tools and say
// what is done and what is left. Its words are the turn's answer (with
// ErrLimit); a tool it calls anyway is not run, and not kept.
func (l *loop) wrapUp(ctx context.Context, pending []Block, why, final string) (string, error) {
	stop := fmt.Errorf("%w: stopped after %s", ErrLimit, why)
	l.log(Line{Ev: "error", Text: stop.Error()})
	if ctx.Err() != nil {
		l.Messages = appendUser(l.Messages, results(pending))
		return final, stop
	}
	ask := "You reached the limit of this turn: " + why + ". Stop here: call no more tools. " +
		"Say in a few lines what is done and what is left (and where it stands), so someone can go on from it; " +
		"if your task asks for a last report line, end with it (the work is not finished: say so)."
	l.log(Line{Ev: "user", Text: ask})
	l.Messages = appendUser(l.Messages, append(pending, Block{Type: "text", Text: ask}))
	keep := l.MaxTokens
	l.MaxTokens = 2000
	res, err := l.call(ctx)
	l.MaxTokens = keep
	if err != nil {
		l.log(Line{Ev: "error", Text: err.Error()})
		return final, stop
	}
	text, _ := split(res.Message) // its tool calls are not run
	if strings.TrimSpace(text) == "" {
		l.logUsage(res.Usage)
		return final, stop
	}
	l.Messages = append(l.Messages, Message{Role: "assistant", Content: []Block{{Type: "text", Text: text}}})
	l.log(Line{Ev: "assistant", Text: text, Model: l.ModelID, Stop: "limit"})
	l.logUsage(res.Usage)
	return strings.TrimSpace(text), stop
}

// Tokens says a token count short: 2M, 450k, 812.
func Tokens(n int) string {
	switch {
	case n >= 1_000_000 && n%100_000 == 0:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprint(n)
}

// takeAdded puts the messages that came on add into the next user
// message, and says each one reached the turn (EventAdded).
func (l *loop) takeAdded(add <-chan Added, pending []Block) []Block {
	for add != nil {
		select {
		case a, ok := <-add:
			if !ok {
				return pending
			}
			if strings.TrimSpace(a.Text) == "" {
				continue
			}
			l.log(Line{Ev: "added", Text: a.Text})
			l.Decisions = append(l.Decisions, "Added while you worked: "+a.Text)
			pending = append(pending, Block{Type: "text", Text: a.Text})
			l.emit(Event{Type: EventAdded, ID: a.ID, Text: a.Text})
		default:
			return pending
		}
	}
	return pending
}

// results are the tool results among blocks.
func results(blocks []Block) []Block {
	var out []Block
	for _, b := range blocks {
		if b.Type == "tool_result" {
			out = append(out, b)
		}
	}
	return out
}

func split(m Message) (string, []Block) {
	var text []string
	var calls []Block
	for _, b := range m.Content {
		switch b.Type {
		case "text":
			text = append(text, b.Text)
		case "tool_use":
			calls = append(calls, b)
		}
	}
	return strings.Join(text, "\n"), calls
}

var errBadInput = errors.New("tool input was not a valid JSON object; resend")

// objectInputs makes every tool_use input of m a JSON object: one that is
// not (cut off, malformed, a string, null...) is kept as {}, so the history
// stays valid for the API (it would refuse every later request), and the
// ids of those calls are returned, to be answered with an error.
func objectInputs(m Message) (Message, map[string]bool) {
	var bad map[string]bool
	for i, b := range m.Content {
		if b.Type != "tool_use" {
			continue
		}
		var obj map[string]json.RawMessage
		if len(bytes.TrimSpace(b.Input)) == 0 || (json.Unmarshal(b.Input, &obj) == nil && obj != nil) {
			continue
		}
		if bad == nil {
			bad = map[string]bool{}
			m.Content = append([]Block(nil), m.Content...) // the caller's blocks stay as they are
		}
		m.Content[i].Input = json.RawMessage("{}")
		bad[b.ID] = true
	}
	return m, bad
}

// call asks the model, its answer streaming as events.
func (l *loop) call(ctx context.Context) (Response, error) {
	defs := l.defs()
	l.Messages = closeCalls(l.Messages) // never send a call without its result
	max := l.MaxTokens
	if max <= 0 {
		max = 16000
	}
	l.emit(Event{Type: EventMessageStart})
	res, err := l.Model.Stream(ctx, Request{Model: l.ModelID, System: l.System, Messages: l.Messages, Tools: defs, MaxTokens: max + l.Think, Thinking: l.Think}, func(d Delta) {
		if d.Restart { // the answer broke off and is asked again
			l.emit(Event{Type: EventMessageEnd, Stop: "retry", Error: "the answer broke off; it is asked again"})
			l.emit(Event{Type: EventMessageStart})
			return
		}
		if d.Thinking != "" {
			l.emit(Event{Type: EventThinking, Text: d.Thinking})
			return
		}
		if d.Tool != "" {
			l.emit(Event{Type: EventToolCall, Tool: d.Tool})
			return
		}
		l.emit(Event{Type: EventText, Text: d.Text})
	})
	if err != nil {
		return res, err
	}
	l.emit(Event{Type: EventMessageEnd, Stop: res.StopReason})
	return res, nil
}

// run runs one tool call and returns its result.
func (l *loop) run(ctx context.Context, c Block, badInput bool) Block {
	l.emit(Event{Type: EventToolStart, ID: c.ID, Tool: c.Name, Args: c.Input})
	trace(ctx, Trace{Ev: "tool", Tool: c.Name})
	began := time.Now()
	out, err := "", fmt.Errorf("there is no tool %q", c.Name)
	var images []Image
	if badInput { // the call is not run: the model is told, and resends
		err = errBadInput
	}
	for _, t := range l.offered() {
		if badInput {
			break
		}
		if t.Def.Name == c.Name {
			if len(l.Check) > 0 {
				cb := time.Now()
				err = check(ctx, l.Check, l.Dir, c.Name, c.Input, t.live)
				ct := Trace{Ev: "check", Tool: c.Name, Took: max(time.Since(cb), time.Millisecond)}
				if err != nil {
					ct.Err = oneLine(err.Error())
				}
				trace(ctx, ct)
				if err != nil {
					break
				}
			}
			var end func()
			if l.Serial != nil {
				end = l.Serial(c.Name, c.Input) // it may wait for another turn's change
			}
			if t.See != nil {
				out, images, err = t.See(ctx, c.Input)
			} else {
				out, err = t.Run(ctx, c.Input)
			}
			if end != nil {
				end()
			}
			break
		}
	}
	res := Block{Type: "tool_result", ToolUseID: c.ID, Content: out, Images: images}
	ran := Trace{Ev: "tool", Tool: c.Name, Took: max(time.Since(began), time.Millisecond)}
	if err != nil {
		res.Content, res.IsError, res.Images = err.Error(), true, nil
		ran.Err = oneLine(err.Error())
	}
	trace(ctx, ran)
	if c.Name == "question" && err == nil {
		var q struct{ Question string }
		_ = json.Unmarshal(c.Input, &q)
		l.Decisions = append(l.Decisions, "You asked: "+q.Question+"\n  "+oneLine(out))
	}
	l.emit(Event{Type: EventToolEnd, ID: c.ID, Tool: c.Name, Text: res.Content, IsError: res.IsError})
	line := Line{Ev: "result", ID: c.ID, Tool: c.Name, Text: res.Content, Error: res.IsError}
	for _, im := range res.Images {
		line.Images = append(line.Images, im.Path)
	}
	l.log(line)
	return res
}

// thoughts are the thinking blocks of m, as the conversation keeps them.
func thoughts(m Message) []Thought {
	var out []Thought
	for _, b := range m.Content {
		switch b.Type {
		case "thinking":
			out = append(out, Thought{Text: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			out = append(out, Thought{Redacted: b.Data})
		}
	}
	return out
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (l *loop) emit(e Event) {
	if l.on != nil {
		l.on(e)
	}
}

func (l *loop) log(e Line) {
	if l.Log == nil {
		return
	}
	e.At = l.clock()
	_ = l.Log.Write(e)
}

func (l *loop) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *loop) logUsage(u Usage) {
	l.Usage.In += u.In
	l.Usage.Out += u.Out
	l.Usage.CacheRead += u.CacheRead
	l.Usage.CacheWrite += u.CacheWrite
	l.context = u.In + u.CacheRead + u.CacheWrite + u.Out
	cost := Cost(l.ModelID, u)
	l.cost += cost
	l.log(Line{Ev: "usage", In: u.In, Out: u.Out, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Cost: cost})
}

// compacting runs fn, a compaction, traced: when it begins and how long it
// took.
func compacting(ctx context.Context, fn func() error) error {
	trace(ctx, Trace{Ev: "compact"})
	began := time.Now()
	err := fn()
	t := Trace{Ev: "compact", Took: max(time.Since(began), time.Millisecond)}
	if err != nil {
		t.Err = err.Error()
	}
	trace(ctx, t)
	return err
}

// defs are the definitions of the tools of this turn, as the model gets
// them.
func (l *loop) defs() []ToolDef {
	tools := l.offered()
	defs := make([]ToolDef, len(tools))
	for i, t := range tools {
		defs[i] = t.Def
	}
	return defs
}
