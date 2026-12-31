package oar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Marks are what the agent chose to keep (its keep tool): short texts,
// each of a kind (a decision and its reason, a promise, an open thread, a
// lesson), that every compaction keeps word for word, after the anchors
// and before the summary. A mark lives until the agent drops it or its
// Until has passed. They are kept in a file of their own, next to the
// conversation (MarksFile).

// Mark is one thing the agent keeps.
type Mark struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // one of MarkKinds
	Text string `json:"text"`
	// At is when it was marked; Until when it stops mattering (zero:
	// until it is dropped).
	At    time.Time `json:"at"`
	Until time.Time `json:"until,omitzero"`
}

// MarkKinds are the kinds of marks, in the order a compaction keeps them.
var MarkKinds = []string{"decision", "promise", "open", "lesson"}

// markHeads are the headings of the kinds in a compaction's brief.
var markHeads = map[string]string{"decision": "Decisions", "promise": "Promises", "open": "Open threads", "lesson": "Lessons"}

// MarksMax is how many bytes of text all live marks hold at most: the keep
// tool refuses a mark past it (and says so), so nothing is cut.
const MarksMax = 4 << 10

// MarksExt ends the name of a marks file.
const MarksExt = ".keep.json"

// MarksFile is the marks file of the conversation file conv: next to it,
// with the same name.
func MarksFile(conv string) string {
	return strings.TrimSuffix(conv, Ext) + MarksExt
}

// marksData is a marks file.
type marksData struct {
	Next  int    `json:"next"` // the number of the next mark's id
	Marks []Mark `json:"marks"`
}

// markStore holds the marks of a session: in their file, or in memory
// when it has none.
type markStore struct {
	path string
	now  func() time.Time // nil: time.Now
	mu   sync.Mutex
	mem  marksData
}

func (s *markStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func readMarks(path string) (marksData, error) {
	var d marksData
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, fmt.Errorf("the marks in %s: %w", path, err)
	}
	return d, nil
}

func (s *markStore) load() (marksData, error) {
	if s.path == "" {
		return marksData{Next: s.mem.Next, Marks: slices.Clone(s.mem.Marks)}, nil
	}
	return readMarks(s.path)
}

// save writes d without the marks that have expired, whole (a new file
// put in place of the old).
func (s *markStore) save(d marksData) error {
	d.Marks = liveMarks(d.Marks, s.clock())
	if s.path == "" {
		s.mem = d
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, 10)
	return replaceFile(s.path, b)
}

// live are the marks that still matter now.
func (s *markStore) live() ([]Mark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return nil, err
	}
	return liveMarks(d.Marks, s.clock()), nil
}

// Marks are the live marks in the marks file path: not dropped, not
// expired at now.
func Marks(path string, now time.Time) ([]Mark, error) {
	d, err := readMarks(path)
	if err != nil {
		return nil, err
	}
	return liveMarks(d.Marks, now), nil
}

// DropMarks lets the marks ids in the marks file path go: dropped are
// those it had, missing those it did not (gone already, or never kept).
func DropMarks(path string, ids []string) (dropped, missing []string, err error) {
	s := &markStore{path: path}
	d, err := s.load()
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		i := slices.IndexFunc(d.Marks, func(m Mark) bool { return m.ID == id })
		if i < 0 {
			missing = append(missing, id)
			continue
		}
		d.Marks = slices.Delete(d.Marks, i, i+1)
		dropped = append(dropped, id)
	}
	if len(dropped) > 0 {
		err = s.save(d)
	}
	return dropped, missing, err
}

func liveMarks(ms []Mark, now time.Time) []Mark {
	var out []Mark
	for _, m := range ms {
		if m.Until.IsZero() || now.Before(m.Until) {
			out = append(out, m)
		}
	}
	return out
}

// MarksSize is how many bytes of text ms hold (what MarksMax counts).
func MarksSize(ms []Mark) int {
	n := 0
	for _, m := range ms {
		n += len(m.Text)
	}
	return n
}

// keepInput is what the keep tool is given.
type keepInput struct {
	Text  string
	Kind  string
	Until string
	Drop  []string
	List  bool
}

func (in *keepInput) UnmarshalJSON(b []byte) error {
	var raw struct {
		Text  string          `json:"text"`
		Kind  string          `json:"kind"`
		Until string          `json:"until"`
		Drop  json.RawMessage `json:"drop"`
		List  bool            `json:"list"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	in.Text, in.Kind, in.Until, in.List = raw.Text, raw.Kind, raw.Until, raw.List
	if len(raw.Drop) == 0 || string(raw.Drop) == "null" {
		return nil
	}
	var one string
	if json.Unmarshal(raw.Drop, &one) == nil { // one id, or several in a line
		in.Drop = strings.FieldsFunc(one, func(r rune) bool { return r == ',' || r == ' ' })
		return nil
	}
	return json.Unmarshal(raw.Drop, &in.Drop)
}

// keepName is the keep tool's name.
const keepName = "keep"

// keepTool is the keep tool over s.
func keepTool(s *markStore) Tool {
	return Tool{
		Def: ToolDef{Name: keepName, Description: "Mark a short text to keep word for word when this conversation is compacted (what is not marked may be summarised away): a decision and its reason, a promise, an open thread, a lesson. " +
			"until: when it stops mattering (a date 2026-12-01, a time 2026-12-01T15:00, or a duration such as 3h or 2d). " +
			"drop: the ids of marks you no longer need (done, changed, no longer true). list: show your marks. " +
			"Keep marks short: together they hold at most 4 KB.",
			InputSchema: schema(`{"type":"object","properties":{"text":{"type":"string","description":"what to keep, short and whole (a decision with its reason)"},"kind":{"type":"string","enum":["decision","promise","open","lesson"],"description":"default: decision"},"until":{"type":"string","description":"when it stops mattering (optional)"},"drop":{"type":"array","items":{"type":"string"},"description":"ids of marks to let go"},"list":{"type":"boolean","description":"show the live marks"}}}`)},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in keepInput
			if err := json.Unmarshal(input, &in); err != nil {
				return "", fmt.Errorf("the tool's input is not valid: %v", err)
			}
			return s.keep(in)
		},
	}
}

// keep does what the keep tool was asked: drop, then mark, then say what
// is kept.
func (s *markStore) keep(in keepInput) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	text := strings.TrimSpace(in.Text)
	if text == "" && len(in.Drop) == 0 && !in.List {
		return "", errors.New("give text to keep, drop to let marks go, or list")
	}
	d, err := s.load()
	if err != nil {
		return "", err
	}
	d.Marks = liveMarks(d.Marks, now)
	var said []string
	var missing []string
	for _, id := range in.Drop {
		id = strings.TrimSpace(id)
		i := slices.IndexFunc(d.Marks, func(m Mark) bool { return m.ID == id })
		if i < 0 {
			missing = append(missing, id)
			continue
		}
		d.Marks = slices.Delete(d.Marks, i, i+1)
		said = append(said, "dropped "+id)
	}
	if text != "" {
		kind := strings.ToLower(strings.TrimSpace(in.Kind))
		if kind == "" {
			kind = "decision"
		}
		if !slices.Contains(MarkKinds, kind) {
			return "", fmt.Errorf("no kind %q: the kinds are %s", in.Kind, strings.Join(MarkKinds, ", "))
		}
		until, err := parseUntil(in.Until, now)
		if err != nil {
			return "", err
		}
		if n := MarksSize(d.Marks) + len(text); n > MarksMax {
			if len(said) > 0 {
				_ = s.save(d) // what was dropped stays dropped
			}
			return "", fmt.Errorf("not kept: your marks would hold %s, over their cap of %s; drop marks you no longer need (drop) or say it shorter",
				kb(n), kb(MarksMax))
		}
		d.Next++
		m := Mark{ID: "k" + strconv.Itoa(d.Next), Kind: kind, Text: text, At: now, Until: until}
		d.Marks = append(d.Marks, m)
		kept := "kept " + m.ID + " (" + kind
		if !until.IsZero() {
			kept += ", until " + until.Format("2006-01-02 15:04")
		}
		said = append(said, kept+")")
	}
	if len(said) > 0 {
		if err := s.save(d); err != nil {
			return "", err
		}
	}
	if len(missing) > 0 {
		said = append(said, "no mark "+strings.Join(missing, ", ")+" (gone already, or never kept)")
	}
	out := strings.Join(said, "; ")
	if out != "" {
		out += ". "
	}
	out += fmt.Sprintf("%d live marks, %s of %s.", len(d.Marks), kb(MarksSize(d.Marks)), kb(MarksMax))
	if in.List && len(d.Marks) > 0 {
		out += "\n\n" + strings.TrimSpace(marksList(d.Marks))
	}
	return out, nil
}

// kb says a size in bytes short: 812 B, 1.2 KB.
func kb(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1024), ".0") + " KB"
}

// parseUntil reads when a mark stops mattering: a date (the end of that
// day), a time, or a duration from now (90m, 3h, 2d, 1w); "": never.
func parseUntil(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	var t time.Time
	if d, err := time.ParseInLocation("2006-01-02", s, now.Location()); err == nil {
		t = d.AddDate(0, 0, 1)
	} else if d, err := time.Parse(time.RFC3339, s); err == nil {
		t = d
	} else if d, err := time.ParseInLocation("2006-01-02T15:04", s, now.Location()); err == nil {
		t = d
	} else if d, err := time.ParseInLocation("2006-01-02 15:04", s, now.Location()); err == nil {
		t = d
	} else if d, ok := duration(s); ok {
		t = now.Add(d)
	} else {
		return t, fmt.Errorf("until %q: give a date (2026-12-01), a time (2026-12-01T15:00) or a duration (3h, 2d)", s)
	}
	if !t.After(now) {
		return t, fmt.Errorf("until %q has passed already", s)
	}
	return t, nil
}

// duration reads a Go duration, or a number of days (d) or weeks (w).
func duration(s string) (time.Duration, bool) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, d > 0
	}
	for unit, d := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if n, err := strconv.ParseFloat(strings.TrimSuffix(s, unit), 64); err == nil && strings.HasSuffix(s, unit) && n > 0 {
			return time.Duration(n * float64(d)), true
		}
	}
	return 0, false
}

// marksTitle starts the marks block of a compaction's brief.
const marksTitle = "## Marks (what you chose to keep, word for word)"

// marksList is ms grouped by kind, each with its id (and until).
func marksList(ms []Mark) string {
	var b strings.Builder
	for _, kind := range MarkKinds {
		first := true
		for _, m := range ms {
			if m.Kind != kind {
				continue
			}
			if first {
				b.WriteString("### " + markHeads[kind] + "\n")
				first = false
			}
			b.WriteString("- " + m.ID + ": " + m.Text)
			if !m.Until.IsZero() {
				b.WriteString(" (until " + m.Until.Format("2006-01-02 15:04") + ")")
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

// MarksBlock is the marks as a compaction's brief carries them: a block of
// their own, after the anchors and before the summary ("" when there are
// none). Marks over MarksMax (a file changed by hand) are all kept, and
// the block says so.
func MarksBlock(ms []Mark) string {
	if len(ms) == 0 {
		return ""
	}
	s := marksTitle + "\n" + marksList(ms)
	if n := MarksSize(ms); n > MarksMax {
		s += fmt.Sprintf("[the marks hold %s, over their cap of %s: drop the ones you no longer need]\n", kb(n), kb(MarksMax))
	}
	return s + "\n"
}

// lettingGo is the short turn before a compaction in which the agent
// drops the marks it no longer needs.
const lettingGo = `Stop for a moment: this conversation is about to be compacted. The marks below are kept word for word; the rest becomes a summary. Call the keep tool with drop for each mark you no longer need (done, changed, no longer true), and keep (briefly) anything you must not lose that is not marked yet. Call no other tool, and answer in one line.

`

// letGo gives the agent its short turn to let marks go before a
// compaction (only when it has marks). Only its keep calls run; the turn
// itself is not kept (the compaction replaces it). pending is the
// conversation's next message.
func (l *loop) letGo(ctx context.Context, pending []Block) {
	if l.Marks == nil {
		return
	}
	ms, err := l.Marks.live()
	if err != nil || len(ms) == 0 {
		return // marksBlock says what went wrong
	}
	msgs := append([]Message(nil), l.Messages...)
	msgs = appendUser(msgs, append(append([]Block(nil), pending...), Block{Type: "text", Text: lettingGo + strings.TrimSpace(MarksBlock(ms))}))
	defs := l.defs()
	res, err := l.Model.Stream(ctx, Request{Model: l.ModelID, System: l.System, Messages: msgs, Tools: defs, MaxTokens: 2000 + l.Think, Thinking: l.Think}, nil)
	if err != nil {
		l.log(Line{Ev: "error", Text: "letting go of marks: " + err.Error()})
		return
	}
	l.logUsage(res.Usage)
	tool := keepTool(l.Marks)
	var said []string
	for _, c := range res.Message.Content {
		if c.Type != "tool_use" || c.Name != keepName {
			continue
		}
		out, err := tool.Run(ctx, c.Input)
		if err != nil {
			out = err.Error()
		}
		said = append(said, out)
	}
	if len(said) > 0 {
		l.log(Line{Ev: "marks", Text: strings.Join(said, "\n")})
	}
}

// marksBlock is the block of the session's live marks for a brief ("":
// none). Marks over the cap are kept all the same, and the conversation
// file says so; marks that cannot be read are said in the brief and in
// the file, never lost silently.
func (l *loop) marksBlock() string {
	if l.Marks == nil {
		return ""
	}
	ms, err := l.Marks.live()
	if err != nil {
		l.log(Line{Ev: "error", Text: "the marks: " + err.Error()})
		return marksTitle + "\n[your marks could not be read: " + err.Error() + "]\n\n"
	}
	if n := MarksSize(ms); n > MarksMax {
		l.log(Line{Ev: "marks", Text: fmt.Sprintf("the marks hold %s, over their cap of %s; all are kept", kb(n), kb(MarksMax))})
	}
	return MarksBlock(ms)
}

// replaceFile puts b in path whole: written to a temporary file of its
// own (two writers never share one), then put in place of the old.
func replaceFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
