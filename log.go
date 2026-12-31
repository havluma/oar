package oar

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Log is a conversation file in the oar's format (Line): one line
// per event, appended as it happens.
type Log struct {
	Path string
	mu   sync.Mutex
}

// Write appends one event.
func (g *Log) Write(e Line) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(g.Path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(g.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	// every sign as it is (no \u003c for <, > and &): a person reads it
	// as written; the encoder ends the line
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return err
	}
	_, err = f.Write(b.Bytes())
	return err
}

// Restore rebuilds a conversation from its file: the messages since the
// last compaction (which starts them with its brief), the task as first
// given and the decisions taken. A missing file is a new conversation.
func Restore(path string) (msgs []Message, brief string, decisions []string, err error) {
	r, err := restore(path)
	return r.msgs, r.brief, r.decisions, err
}

// Forget appends to the conversation at path that its latest turn is forgotten: when that was
// one prompt and one answer with no tool call, Restore leaves both out (the file stays a log).
func Forget(path string) error {
	return (&Log{Path: path}).Write(Line{At: time.Now(), Ev: "forget"})
}

// restored is a conversation as its file holds it.
type restored struct {
	msgs      []Message
	brief     string
	decisions []string
	// context is the size in tokens of the latest call's context (0
	// after a compaction): a session opened from the file knows whether
	// it is time to compact before its first call.
	context int
}

func restore(path string) (restored, error) {
	var (
		msgs      []Message
		brief     string
		decisions []string
		context   int
		turnStart = -1 // where the latest turn's prompt begins in msgs
	)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return restored{}, nil
		}
		return restored{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<26)
	asked := map[string]string{} // question call id: its question
	for sc.Scan() {
		var l Line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		switch l.Ev {
		case "user", "added":
			if brief == "" && l.Ev == "user" {
				brief = l.Text
			}
			if l.Ev == "added" {
				decisions = append(decisions, "Added while you worked: "+l.Text)
			}
			if l.Ev == "user" {
				turnStart = len(msgs)
			}
			msgs = appendUser(msgs, []Block{{Type: "text", Text: l.Text}})
		case "forget": // the latest turn, when it was a prompt and an answer with no call, leaves the history
			if tail := msgs[max(turnStart, 0):]; turnStart >= 0 && len(tail) > 0 && len(tail) <= 2 && tail[0].Role == "user" && (len(tail) == 1 || !slices.ContainsFunc(tail[1].Content, func(b Block) bool { return b.Type == "tool_use" })) {
				msgs = msgs[:turnStart]
			}
			turnStart = -1
		case "assistant":
			if l.Stop == "stopped" && l.Text == "" && len(l.Calls) == 0 {
				continue
			}
			m := Message{Role: "assistant"}
			for _, t := range l.Thoughts {
				if t.Redacted != "" {
					m.Content = append(m.Content, Block{Type: "redacted_thinking", Data: t.Redacted})
				} else if t.Signature != "" {
					m.Content = append(m.Content, Block{Type: "thinking", Thinking: t.Text, Signature: t.Signature})
				}
			}
			if strings.TrimSpace(l.Text) != "" {
				m.Content = append(m.Content, Block{Type: "text", Text: l.Text})
			}
			for _, c := range l.Calls {
				m.Content = append(m.Content, Block{Type: "tool_use", ID: c.ID, Name: c.Tool, Input: c.Args})
				if c.Tool == "question" {
					var q struct{ Question string }
					_ = json.Unmarshal(c.Args, &q)
					asked[c.ID] = q.Question
				}
			}
			if len(m.Content) > 0 {
				msgs = append(msgs, m)
			}
		case "result":
			res := Block{Type: "tool_result", ToolUseID: l.ID, Content: l.Text, IsError: l.Error}
			for _, p := range l.Images {
				if im, err := LoadImage(p); err == nil {
					res.Images = append(res.Images, im)
				} else {
					res.Content += "\n(the picture " + p + " is no longer there)"
				}
			}
			msgs = appendUser(msgs, []Block{res})
			if q, ok := asked[l.ID]; ok && !l.Error {
				decisions = append(decisions, "You asked: "+q+"\n  "+oneLine(l.Text))
			}
		case "usage":
			context = l.In + l.CacheRead + l.CacheWrite + l.Out
		case "compaction":
			context, turnStart = 0, -1
			var kept []Message
			if l.Keep > 0 && l.Keep < len(msgs) {
				kept = msgs[len(msgs)-l.Keep:]
			}
			msgs = withKept(l.Summary, kept)
		}
	}
	return restored{msgs: closeCalls(msgs), brief: brief, decisions: decisions, context: context}, sc.Err()
}

// closeCalls answers tool calls that never got a result (a turn was
// stopped while they ran, perhaps long ago in a resumed conversation), so
// the conversation can go on: every tool_use is answered in the message
// right after it, and a result whose call is not right before it is
// dropped (the API refuses both).
func closeCalls(msgs []Message) []Message {
	var out []Message
	for i, m := range msgs {
		if m.Role != "assistant" {
			out = appendUser(out, onlyAnswers(m.Content, out))
			continue
		}
		out = append(out, m)
		got := map[string]bool{}
		if i+1 < len(msgs) && msgs[i+1].Role == "user" {
			for _, b := range msgs[i+1].Content {
				if b.Type == "tool_result" {
					got[b.ToolUseID] = true
				}
			}
		}
		var missing []Block
		for _, b := range m.Content {
			if b.Type == "tool_use" && !got[b.ID] {
				missing = append(missing, Block{Type: "tool_result", ToolUseID: b.ID, Content: "stopped before it finished", IsError: true})
			}
		}
		if len(missing) > 0 {
			out = append(out, Message{Role: "user", Content: missing})
		}
	}
	return out
}

// onlyAnswers are blocks without the tool results that answer no call of
// the assistant message last in before (at its end, or just before the
// user message there).
func onlyAnswers(blocks []Block, before []Message) []Block {
	calls := map[string]bool{}
	a := len(before) - 1
	if a >= 0 && before[a].Role != "assistant" {
		a--
	}
	if a >= 0 && before[a].Role == "assistant" {
		for _, b := range before[a].Content {
			if b.Type == "tool_use" {
				calls[b.ID] = true
			}
		}
	}
	var keep []Block
	for _, b := range blocks {
		if b.Type != "tool_result" || calls[b.ToolUseID] {
			keep = append(keep, b)
		}
	}
	return keep
}

// Seed starts the conversation file at path with a brief, as if an earlier
// conversation had been compacted into it (one that went on elsewhere,
// say with another agent). A file that is there already is kept as it is.
func Seed(path, model, dir, brief string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	g := &Log{Path: path}
	now := time.Now()
	if err := g.Write(Line{At: now, Ev: "start", Model: model, Dir: dir}); err != nil {
		return err
	}
	return g.Write(Line{At: now, Ev: "compaction", Summary: brief})
}
