package oar

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
)

// defaultCompactAt is the context size from which a conversation is
// compacted (the models it is made for read 200k tokens).
const defaultCompactAt = 150000

// compactAsk is how the model is asked for the brief of the work so far.
const compactAsk = `Stop working for a moment and write the brief of this conversation so far, for yourself to go on from after the conversation is shortened. Answer only with the brief, in plain text, no tools:
- the decisions taken and why (what was chosen, what was ruled out), each one;
- what is done (files changed, commands that passed or failed, pull requests, commits);
- what is still to do, in order, and anything you were waiting for;
- facts found that the rest depends on (paths, names, numbers, errors).
Keep every decision; leave out how you got there.`

func (l *loop) shouldCompact() bool {
	at := l.CompactAt
	if at < 0 {
		return false
	}
	if at == 0 {
		at = defaultCompactAt
	}
	return l.context >= at
}

// compact replaces the conversation with its brief: the task as given and
// the decisions taken on the way word for word, and the model's own
// summary of the work. pending (the next user message, e.g. tool results)
// is part of what is summarised.
func (l *loop) compact(ctx context.Context, pending []Block) error {
	if l.Checkpoint {
		return l.checkpoint(ctx, pending, keepTokens)
	}
	msgs := append([]Message(nil), l.Messages...)
	msgs = appendUser(msgs, append(append([]Block(nil), pending...), Block{Type: "text", Text: compactAsk}))
	if len(msgs) < 2 {
		return errors.New("nothing to compact yet")
	}
	l.letGo(ctx, pending)
	marks := l.marksBlock()
	if marks != "" {
		msgs = append([]Message(nil), l.Messages...)
		msgs = appendUser(msgs, append(append([]Block(nil), pending...), Block{Type: "text", Text: compactAsk + "\n" + marksNote}))
	}
	defs := l.defs()
	res, err := l.Model.Stream(ctx, Request{Model: l.ModelID, System: l.System, Messages: msgs, Tools: defs, MaxTokens: 8000 + l.Think, Thinking: l.Think}, nil)
	if err != nil {
		return err
	}
	l.logUsage(res.Usage)
	summary, _ := split(res.Message)
	if strings.TrimSpace(summary) == "" {
		return errors.New("the model gave no brief")
	}
	brief := l.briefText(summary, marks)
	l.Messages = []Message{{Role: "user", Content: []Block{{Type: "text", Text: brief}}}}
	l.context = 0
	l.log(Line{Ev: "compaction", Summary: brief})
	return nil
}

// marksNote tells the model writing a summary that the marks are kept
// by themselves.
const marksNote = "The marks (the block \"" + marksTitle + "\") are kept word for word by themselves, before your summary: do not repeat them in it."

// briefText is what a compacted conversation starts with: the anchors,
// the agent's marks (their block), the task, the decisions and the
// summary.
func (l *loop) briefText(summary, marks string) string {
	var b strings.Builder
	b.WriteString("This conversation was compacted. ")
	if a := AnchorsBlock(l.Anchors); a != "" {
		b.WriteString("\n\n" + a)
	}
	if marks != "" {
		if !strings.HasSuffix(b.String(), "\n\n") {
			b.WriteString("\n\n")
		}
		b.WriteString(marks)
	}
	b.WriteString("Your task, as it was given:\n\n")
	b.WriteString(strings.TrimSpace(l.Brief))
	if len(l.Decisions) > 0 {
		b.WriteString("\n\n## Decisions taken on the way (word for word)\n")
		for _, d := range l.Decisions {
			b.WriteString("- " + d + "\n")
		}
	}
	b.WriteString("\n\n## The work so far (your own brief)\n")
	b.WriteString(withoutBlock(strings.TrimSpace(summary), marksTitle))
	b.WriteString("\n\nGo on from here.")
	return b.String()
}

// The checkpoint (Config.Checkpoint): a structured summary of a long-running conversation
// (goal, constraints, progress, decisions, next steps, context), updated from the one before.
const checkpointFormat = `## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers different tasks.]

## Constraints & Preferences
- [Any constraints, preferences, or requirements mentioned by user]
- [Or "(none)" if none were mentioned]

## Progress
### Done
- [x] [Completed tasks/changes]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Any data, examples, or references needed to continue]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, and error messages.
Keep the whole summary under about 4,000 words: shorten or drop what is done first, never the next steps.`

// checkpointMax is the most tokens a checkpoint may take (besides thinking). One cut
// at the limit is thrown away whole, so it lies well over the length asked for: at 8000 a
// long-lived conversation failed 59 times in a day.
const checkpointMax = 16000

const checkpointAsk = `Stop for a moment, call no tools: the messages above are a conversation to summarize. Create a structured context checkpoint summary that you will use to continue the work after the conversation is shortened. Answer only with the summary.

Use this EXACT format:

` + checkpointFormat

const checkpointUpdate = `Stop for a moment, call no tools: the conversation above starts with your earlier checkpoint; the messages after it are NEW. Update the checkpoint with them and answer only with the updated summary. RULES:
- PRESERVE the information from the previous summary that still matters
- ADD new progress, decisions, and context from the new messages
- UPDATE the Progress section: move items from "In Progress" to "Done" when completed
- UPDATE "Next Steps" based on what was accomplished
- If something is no longer relevant, you may remove it

Use this EXACT format:

` + checkpointFormat

// CheckpointHead starts a conversation compacted into its checkpoint
// (Config.Checkpoint); a brief that starts with it is updated, not
// written anew, at the next compaction.
const CheckpointHead = "This conversation was compacted. Your checkpoint of it so far:"

// keepTokens is about how many tokens of the latest turns a checkpoint
// keeps word for word.
const keepTokens, restKeepTokens = 20000, 2000 // a rest keeps the last exchange

// checkpoint replaces the conversation with its checkpoint. Between
// turns (keep: a token budget; none during a turn) the latest whole turns, up to keep, stay as they
// were; during a turn (pending: its next message, say tool results) all
// of it is summarised and the turn's prompt comes after the checkpoint
// word for word.
func (l *loop) checkpoint(ctx context.Context, pending []Block, keep int) error {
	n := 0
	if len(pending) == 0 {
		n = keepRecent(l.Messages, keep)
	}
	old := append([]Message(nil), l.Messages[:len(l.Messages)-n]...)
	if len(old) == 0 || (len(old) == 1 && len(pending) == 0) {
		return errors.New("nothing to compact yet")
	}
	ask := checkpointAsk
	if startsWithCheckpoint(old) {
		ask = checkpointUpdate
	}
	anchors := AnchorsBlock(l.Anchors)
	if anchors != "" {
		ask += "\n\nThe anchors (the block \"" + anchorsTitle + "\") are kept word for word by themselves, before your summary: do not repeat them in it."
	}
	l.letGo(ctx, pending)
	marks := l.marksBlock()
	if marks != "" {
		ask += "\n\n" + marksNote
	}
	msgs := appendUser(old, append(append([]Block(nil), pending...), Block{Type: "text", Text: ask}))
	defs := l.defs()
	res, err := l.Model.Stream(ctx, Request{Model: l.ModelID, System: l.System, Messages: msgs, Tools: defs, MaxTokens: checkpointMax + l.Think, Thinking: l.Think}, nil)
	if err != nil {
		return err
	}
	l.logUsage(res.Usage)
	summary, _ := split(res.Message)
	if strings.TrimSpace(summary) == "" || res.StopReason == "max_tokens" {
		return errors.New("the model gave no whole checkpoint")
	}
	brief := CheckpointHead + "\n\n" + anchors + marks + withoutBlock(withoutAnchors(strings.TrimSpace(summary)), marksTitle)
	if len(pending) > 0 && strings.TrimSpace(l.prompt) != "" {
		brief += "\n\nThe message you are answering now, as it was given:\n\n" + strings.TrimSpace(l.prompt) +
			"\n\nGo on from here: what you did for it so far is in the checkpoint."
	}
	l.Messages = withKept(brief, l.Messages[len(l.Messages)-n:])
	l.context = 0
	l.log(Line{Ev: "compaction", Summary: brief, Keep: n})
	return nil
}

// AnchorsMax is how much of the anchors file a compaction keeps.
const AnchorsMax = 4 << 10

const anchorsTitle = "## Anchors (kept word for word at every compaction)"

// Anchors is the text of the anchors file (at most AnchorsMax, never
// cutting a character) and whether it was cut; "" when there is none.
func Anchors(path string) (text string, cut bool) {
	if path == "" {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(strings.TrimPrefix(string(b), "\ufeff"))
	if len(s) > AnchorsMax {
		s, cut = strings.TrimSpace(s[:runeStart(s, AnchorsMax)]), true
	}
	return s, cut
}

// AnchorsBlock is the anchors as a compaction's brief carries them: a
// block of their own, before the summary ("" when there are none).
func AnchorsBlock(path string) string {
	text, cut := Anchors(path)
	if text == "" {
		return ""
	}
	if cut {
		text += "\n[… the anchors go on past their limit; the rest is not kept]"
	}
	return anchorsTitle + "\n" + text + "\n\n"
}

// withoutAnchors takes an anchors block the model repeated out of its
// summary (they are kept by themselves).
func withoutAnchors(summary string) string { return withoutBlock(summary, anchorsTitle) }

// withoutBlock takes the block that starts with title (up to the next
// "## " heading) out of summary.
func withoutBlock(summary, title string) string {
	i := strings.Index(summary, title)
	if i < 0 {
		return summary
	}
	rest := summary[i+len(title):]
	if j := strings.Index(rest, "\n## "); j >= 0 {
		rest = rest[j+1:]
	} else {
		rest = ""
	}
	return strings.TrimSpace(summary[:i] + rest)
}

// startsWithCheckpoint: the conversation begins with a checkpoint.
func startsWithCheckpoint(msgs []Message) bool {
	if len(msgs) == 0 || msgs[0].Role != "user" {
		return false
	}
	for _, b := range msgs[0].Content {
		if b.Type == "text" && strings.HasPrefix(b.Text, CheckpointHead) {
			return true
		}
	}
	return false
}

// withKept is a conversation that starts with brief and goes on with kept.
func withKept(brief string, kept []Message) []Message {
	out := []Message{{Role: "user", Content: []Block{{Type: "text", Text: brief}}}}
	// the kept answers' thinking is bound to the prefix the brief replaces
	for _, m := range withoutThinking(kept) {
		if m.Role == "user" {
			out = appendUser(out, m.Content)
			continue
		}
		out = append(out, m)
	}
	return out
}

// keepRecent is how many of the last messages a checkpoint keeps: whole
// turns (from a message of the user's, not tool results) of about budget
// tokens at most, never the whole conversation.
func keepRecent(msgs []Message, budget int) int {
	keep, tokens := 0, 0
	for i := len(msgs) - 1; i >= 1; i-- {
		tokens += estimate(msgs[i])
		if tokens > budget {
			break
		}
		if turnStart(msgs[i]) {
			keep = len(msgs) - i
		}
	}
	return keep
}

// turnStart: m is a message of the user's that begins a turn (text, no
// tool results).
func turnStart(m Message) bool {
	if m.Role != "user" {
		return false
	}
	text := false
	for _, b := range m.Content {
		switch b.Type {
		case "tool_result":
			return false
		case "text":
			text = true
		}
	}
	return text
}

// estimate is about how many tokens m takes (4 bytes a token; a picture
// about 1600).
func estimate(m Message) int {
	n := 0
	for _, b := range m.Content {
		n += (len(b.Text) + len(b.Content) + len(b.Input) + len(b.Thinking)) / 4
		n += 1600 * len(b.Images)
	}
	return n + 10
}

// Compact compacts the conversation now (between turns).
func (l *loop) Compact(ctx context.Context) error { return l.compact(ctx, nil) }

// appendUser adds a user message, joined to the last one when that is a
// user message too (the API wants them to take turns).
func appendUser(msgs []Message, blocks []Block) []Message {
	var keep []Block
	for _, b := range blocks {
		if b.Type != "text" || strings.TrimSpace(b.Text) != "" {
			keep = append(keep, b)
		}
	}
	blocks = keep
	if len(blocks) == 0 {
		return msgs
	}
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		last := msgs[n-1]
		all := append(append([]Block(nil), last.Content...), blocks...)
		// the API wants tool results first in a message
		sort.SliceStable(all, func(i, j int) bool {
			return all[i].Type == "tool_result" && all[j].Type != "tool_result"
		})
		last.Content = all
		msgs[n-1] = last
		return msgs
	}
	return append(msgs, Message{Role: "user", Content: blocks})
}
