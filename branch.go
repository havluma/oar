package oar

// Branching: one conversation's trunk (a system prompt and a shared
// opening) forked into many cheap branches, each with its own rolling
// history. A branch lives in memory only and is forgotten when the caller
// drops it; it touches the disk only when the caller saves it.
//
//	t, err := oar.NewTrunk(ctx, oar.Config{Model: "anthropic:haiku"}, system, nil, 6)
//	b := t.Branch()
//	answer, err := b.Say(ctx, "Where do we sail?")

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"
)

// Trunk is the shared start of a conversation's branches. It does not
// change once made: any number of branches may use it at once.
type Trunk struct {
	model    Model
	id       string
	system   string
	opening  []Message
	keep     int
	thinking int
	answer   int // tokens per answer (Config.MaxAnswer)
}

// Branch is one line of the conversation from a trunk: its own history of
// at most the trunk's last keep turns. Its methods are safe to call at
// once; two Says on one branch take turns.
type Branch struct {
	t    *Trunk
	turn sync.Mutex // one Say at a time
	mu   sync.Mutex // history
	hist []Message  // after the opening: user, assistant, user, assistant, ...
}

// NewTrunk makes the trunk of cfg's model (its Model, Provider, Client,
// Auth, Env, Thinking and MaxAnswer count): system is every branch's system prompt,
// opening the messages every branch begins with (user first, kept
// always), keep how many of its last turns (a prompt and its answer) a
// branch keeps (0 or less: all).
func NewTrunk(ctx context.Context, cfg Config, system string, opening []Message, keep int) (*Trunk, error) {
	if len(opening)%2 != 0 {
		return nil, errors.New("the opening must end with the assistant's message (user, assistant, ...)")
	}
	id, err := modelID(cfg)
	if err != nil {
		return nil, &NotStarted{err}
	}
	m, err := client(ctx, cfg)
	if err != nil {
		return nil, &NotStarted{err}
	}
	return &Trunk{model: m, id: id, system: system, opening: withoutThinking(opening), keep: keep, thinking: thinkingOf(cfg), answer: maxAnswer(cfg)}, nil
}

// withoutThinking is a copy of msgs without the thinking blocks of its
// assistant messages: their signatures are bound to the whole prefix they
// were made after, so once that prefix is cut or swapped the API refuses
// them. Thinking of earlier turns may be left out; only an unfinished
// tool-use exchange (the last assistant message calling tools, at most its
// results after it) keeps its thinking.
func withoutThinking(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	open := -1
	if n := len(msgs); n > 0 {
		i := n - 1
		if msgs[i].Role == "user" && i > 0 && allResults(msgs[i]) {
			i--
		}
		if msgs[i].Role == "assistant" && hasCall(msgs[i]) {
			open = i
		}
	}
	for i, m := range msgs {
		out[i] = m
		if m.Role != "assistant" || i == open {
			continue
		}
		var kept []Block
		for _, b := range m.Content {
			if b.Type != "thinking" && b.Type != "redacted_thinking" {
				kept = append(kept, b)
			}
		}
		if len(kept) == len(m.Content) {
			continue
		}
		if len(kept) == 0 {
			kept = []Block{{Type: "text", Text: "…"}}
		}
		out[i].Content = kept
	}
	return out
}

func hasCall(m Message) bool {
	for _, b := range m.Content {
		if b.Type == "tool_use" {
			return true
		}
	}
	return false
}

func allResults(m Message) bool {
	for _, b := range m.Content {
		if b.Type != "tool_result" {
			return false
		}
	}
	return len(m.Content) > 0
}

// Branch forks a new branch from the trunk, with no history of its own.
func (t *Trunk) Branch() *Branch { return &Branch{t: t} }

// Say sends prompt on the branch and gives the model's answer (its text);
// the turn joins the branch's history, the oldest falling off past keep.
// A failed turn leaves the history as it was.
func (b *Branch) Say(ctx context.Context, prompt string) (string, error) {
	b.turn.Lock()
	defer b.turn.Unlock()
	user := Message{Role: "user", Content: []Block{{Type: "text", Text: prompt}}}
	b.mu.Lock()
	msgs := make([]Message, 0, len(b.t.opening)+len(b.hist)+1)
	msgs = append(append(append(msgs, b.t.opening...), b.hist...), user)
	b.mu.Unlock()
	t := b.t
	res, err := t.model.Stream(ctx, Request{Model: t.id, System: t.system, Messages: msgs, MaxTokens: t.answer + t.thinking, Thinking: t.thinking}, nil)
	if err != nil {
		return "", err
	}
	res.Message.Role = "assistant"
	b.mu.Lock()
	b.hist = append(b.hist, user, res.Message)
	if t.keep > 0 && len(b.hist) > 2*t.keep {
		// the kept answers' thinking is bound to the prefix just cut
		b.hist = withoutThinking(b.hist[len(b.hist)-2*t.keep:])
	}
	b.mu.Unlock()
	text, _ := split(res.Message)
	return text, nil
}

// History is the branch's conversation as the model sees it next: the
// trunk's opening, then its own last turns (a copy).
func (b *Branch) History() []Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append(append([]Message(nil), b.t.opening...), b.hist...)
}

// Save writes the branch's conversation to path in the oar's conversation
// format (a start line, then user and assistant lines), only when the
// caller asks.
func (b *Branch) Save(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	now := time.Now().UTC()
	err = enc.Encode(Line{At: now, Ev: "start", Model: b.t.id})
	for _, m := range b.History() {
		if err != nil {
			break
		}
		text, calls := split(m)
		l := Line{At: now, Ev: m.Role, Text: text}
		if m.Role == "assistant" {
			l.Model, l.Thoughts = b.t.id, thoughts(m)
			for _, c := range calls {
				l.Calls = append(l.Calls, Call{ID: c.ID, Tool: c.Name, Args: c.Input})
			}
		}
		err = enc.Encode(l)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
