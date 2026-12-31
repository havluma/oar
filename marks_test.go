package oar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// keepCall is a model answer that calls keep with args.
func keepCall(id string, args map[string]any) Response {
	return calls("", id, keepName, args)
}

// A loop with marks in path ("" in memory), at a clock the test moves.
func marksLoop(t *testing.T, m Model, path string, checkpoint bool) (*loop, *time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.Local)
	clock := func() time.Time { return now }
	store := &markStore{path: path, now: clock}
	l := &loop{Model: m, ModelID: "m", Checkpoint: checkpoint, Marks: store, now: clock,
		Tools: []Tool{keepTool(store)}, Log: &Log{Path: File(t.TempDir(), "h")}}
	return l, &now
}

// Marks the agent keeps in a turn survive a compaction word for word: after
// the anchors, grouped by kind, before the summary (and a summary that
// repeats them loses the copy). Both kinds of brief do it.
func TestMarksSurviveCompaction(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		dir := t.TempDir()
		anchors := filepath.Join(dir, "ANCHORS.md")
		_ = os.WriteFile(anchors, []byte("- Ada decides names."), 0o644)
		decision := "Times stay in UTC, not local time: the report shifts otherwise (Ada, 14 Nov). 間"
		m := &fakeModel{steps: []Response{
			keepCall("t1", map[string]any{"text": decision, "kind": "decision"}),
			keepCall("t2", map[string]any{"text": "Tell Ada when CI is green.", "kind": "promise"}),
			keepCall("t3", map[string]any{"text": "Is the cap per user or per team?", "kind": "open"}),
			says("noted"),
			says("nothing to drop"), // the letting-go turn
			says(marksTitle + "\n- k1: Times stay in UTC\n\n## Goal\n- times"),
		}}
		l, _ := marksLoop(t, m, filepath.Join(dir, "h"+MarksExt), checkpoint)
		l.Anchors = anchors
		if _, err := l.turn(context.Background(), "fix the times", nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := l.compact(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		// the letting-go turn showed the marks and asked to drop
		lg := m.reqs[4].Messages[len(m.reqs[4].Messages)-1].Content
		if q := lg[len(lg)-1].Text; !strings.HasPrefix(q, lettingGo) || !strings.Contains(q, decision) {
			t.Errorf("letting go asked: %s", q)
		}
		ask := m.reqs[5].Messages[len(m.reqs[5].Messages)-1].Content
		if !strings.Contains(ask[len(ask)-1].Text, marksNote) {
			t.Errorf("the summary's ask does not say the marks are kept")
		}
		brief := l.Messages[0].Content[0].Text
		block := marksTitle + "\n### Decisions\n- k1: " + decision + "\n### Promises\n- k2: Tell Ada when CI is green.\n### Open threads\n- k3: Is the cap per user or per team?\n"
		a, k, g := strings.Index(brief, anchorsTitle), strings.Index(brief, block), strings.Index(brief, "## Goal")
		if a < 0 || k < 0 || g < 0 || !(a < k && k < g) || strings.Count(brief, marksTitle) != 1 {
			t.Errorf("checkpoint %v, brief:\n%s", checkpoint, brief)
		}
	}
}

// Marks whose until has passed, and marks the agent drops (in a turn, or
// in its letting-go turn before the compaction), do not survive it.
func TestMarksExpireAndDrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h"+MarksExt)
	m := &fakeModel{steps: []Response{
		keepCall("t1", map[string]any{"text": "Wait for the deploy before testing.", "kind": "open", "until": "1h"}),
		keepCall("t2", map[string]any{"text": "Use the staging key.", "kind": "lesson"}),
		keepCall("t3", map[string]any{"text": "Ship on Friday.", "kind": "promise"}),
		keepCall("t4", map[string]any{"text": "Ruled out: a second table.", "kind": "decision"}),
		keepCall("t5", map[string]any{"drop": "k3"}), // a plain string is taken too
		says("ok"),
		keepCall("lg", map[string]any{"drop": []string{"k2"}}), // letting go
		says("## Goal\n- go on"),
	}}
	l, now := marksLoop(t, m, path, true)
	if _, err := l.turn(context.Background(), "work", nil, nil); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Hour)
	if err := l.compact(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	brief := l.Messages[0].Content[0].Text
	if !strings.Contains(brief, "- k4: Ruled out: a second table.") {
		t.Errorf("the live mark is gone:\n%s", brief)
	}
	for _, gone := range []string{"deploy", "staging", "Friday"} {
		if strings.Contains(brief, gone) {
			t.Errorf("%q survived:\n%s", gone, brief)
		}
	}
	// the letting-go turn saw only the live marks
	lg := m.reqs[6].Messages[len(m.reqs[6].Messages)-1].Content
	if q := lg[len(lg)-1].Text; strings.Contains(q, "deploy") || strings.Contains(q, "Friday") || !strings.Contains(q, "staging") {
		t.Errorf("letting go saw: %s", q)
	}
	ms, err := Marks(path, *now)
	if err != nil || len(ms) != 1 || ms[0].ID != "k4" {
		t.Errorf("marks file: %+v %v", ms, err)
	}
	// the file holds only live marks, and ids are not given twice
	out, err := l.Marks.keep(keepInput{Text: "next", Kind: "lesson"})
	if err != nil || !strings.HasPrefix(out, "kept k5 (lesson)") {
		t.Errorf("%q %v", out, err)
	}
	// no marks: no letting-go turn
	m2 := &fakeModel{steps: []Response{says("hi"), says("## Goal\n- x")}}
	l2, _ := marksLoop(t, m2, "", true)
	_, _ = l2.turn(context.Background(), "hello", nil, nil)
	if err := l2.compact(context.Background(), nil); err != nil || len(m2.reqs) != 2 || strings.Contains(l2.Messages[0].Content[0].Text, marksTitle) {
		t.Errorf("without marks: %d calls, %v", len(m2.reqs), err)
	}
}

// Going over the cap is reported, and nothing is cut: the mark is
// refused (what was dropped in the same call stays dropped); marks over
// the cap from elsewhere are all kept, and the brief says so.
func TestMarksCap(t *testing.T) {
	s := &markStore{}
	big := strings.Repeat("a", MarksMax-100)
	if _, err := s.keep(keepInput{Text: big}); err != nil {
		t.Fatal(err)
	}
	_, err := s.keep(keepInput{Text: strings.Repeat("b", 200), Kind: "lesson"})
	if err == nil || !strings.Contains(err.Error(), "over their cap of 4 KB") {
		t.Fatalf("over the cap: %v", err)
	}
	if ms, _ := s.live(); len(ms) != 1 {
		t.Errorf("%d marks after a refused one", len(ms))
	}
	// letting go makes room
	out, err := s.keep(keepInput{Drop: []string{"k1"}, Text: strings.Repeat("b", 200), Kind: "lesson"})
	if err != nil || !strings.Contains(out, "dropped k1; kept k2 (lesson)") {
		t.Errorf("%q %v", out, err)
	}
	// over the cap anyway (a file changed by hand): all kept, and said
	ms := []Mark{{ID: "k1", Kind: "decision", Text: big}, {ID: "k2", Kind: "lesson", Text: big}}
	b := MarksBlock(ms)
	if !strings.Contains(b, big+"\n### Lessons\n- k2: "+big) || !strings.Contains(b, "over their cap") {
		t.Errorf("block over the cap: %.200s", b)
	}
}

// The keep tool's input: kinds, until, list, and what it refuses.
func TestKeepTool(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.Local)
	s := &markStore{now: func() time.Time { return now }}
	tool := keepTool(s)
	run := func(in string) (string, error) {
		return tool.Run(context.Background(), json.RawMessage(in))
	}
	for _, bad := range []string{`{}`, `{"text":"x","kind":"wish"}`, `{"text":"x","until":"yesterday"}`, `{"text":"x","until":"2026-11-14"}`} {
		if _, err := run(bad); err == nil {
			t.Errorf("%s taken", bad)
		}
	}
	if out, err := run(`{"text":"x","until":"2026-11-20"}`); err != nil || !strings.Contains(out, "kept k1 (decision, until 2026-11-21 00:00)") {
		t.Errorf("%q %v", out, err)
	}
	if out, err := run(`{"drop":["k9"]}`); err != nil || !strings.Contains(out, "no mark k9") {
		t.Errorf("%q %v", out, err)
	}
	if out, err := run(`{"list":true}`); err != nil || !strings.Contains(out, "1 live marks, 1 B of 4 KB.\n\n### Decisions\n- k1: x (until 2026-11-21 00:00)") {
		t.Errorf("list: %q %v", out, err)
	}
	for in, want := range map[string]time.Duration{"90m": 90 * time.Minute, "2d": 48 * time.Hour, "1w": 7 * 24 * time.Hour} {
		if u, err := parseUntil(in, now); err != nil || u.Sub(now) != want {
			t.Errorf("until %s: %v %v", in, u, err)
		}
	}
}

// A session keeps its marks next to its conversation file: the next
// session over the same file has them.
func TestMarksNextToTheConversation(t *testing.T) {
	root, conv := t.TempDir(), t.TempDir()
	file := File(conv, "chore")
	m := &fakeModel{steps: []Response{keepCall("t1", map[string]any{"text": "Keep the old API.", "kind": "decision"}), says("ok")}}
	s, err := Open(context.Background(), Config{Dir: root, File: file, Client: m})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "go", nil, nil); err != nil {
		t.Fatal(err)
	}
	if MarksFile(file) != filepath.Join(conv, "chore"+MarksExt) {
		t.Errorf("marks file %s", MarksFile(file))
	}
	ms, err := Marks(MarksFile(file), time.Now())
	if err != nil || len(ms) != 1 || ms[0].Text != "Keep the old API." {
		t.Errorf("%+v %v", ms, err)
	}
	s2, _ := Open(context.Background(), Config{Dir: root, File: file, Client: m})
	if b := s2.l.marksBlock(); !strings.Contains(b, "- k1: Keep the old API.") {
		t.Errorf("the next session's marks: %q", b)
	}
	// read-only: no keep tool
	if r := markStoreOf(Config{ReadOnly: true, File: file}); r != nil {
		t.Error("a read-only session keeps marks")
	}
}

// A tool of the caller's named keep wins: the oar's own is not offered
// (two tools of one name are refused by the API).
func TestCallerKeepWins(t *testing.T) {
	dir := t.TempDir()
	theirs := Tool{Def: ToolDef{Name: keepName, InputSchema: schema(`{"type":"object"}`)}}
	cfg := Config{Dir: dir, Tools: []Tool{theirs}}
	n := 0
	for _, tl := range configTools(cfg, dir, markStoreOf(cfg)) {
		if tl.Def.Name == keepName {
			n++
		}
	}
	if n != 1 || strings.Contains(System(cfg, dir), toolBlurb[keepName]) {
		t.Errorf("%d keep tools", n)
	}
}

// Marks that cannot be read are not lost silently: the brief and the
// conversation file say so, and the tool refuses to write over them.
func TestUnreadableMarks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h"+MarksExt)
	_ = os.WriteFile(path, []byte("{not json"), 0o644)
	m := &fakeModel{steps: []Response{says("ok"), says("## Goal\n- x")}}
	l, _ := marksLoop(t, m, path, true)
	if _, err := l.turn(context.Background(), "go", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.compact(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if b := l.Messages[0].Content[0].Text; !strings.Contains(b, "your marks could not be read") {
		t.Errorf("brief:\n%s", b)
	}
	if len(m.reqs) != 2 {
		t.Errorf("%d calls: no letting-go turn without readable marks", len(m.reqs))
	}
	if _, err := l.Marks.keep(keepInput{Text: "x"}); err == nil {
		t.Error("kept over an unreadable file")
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Errorf("the file was changed: %q", b)
	}
	found := false
	for _, ln := range readLines(t, l.Log.Path) {
		found = found || (ln.Ev == "error" && strings.Contains(ln.Text, "the marks"))
	}
	if !found {
		t.Error("the conversation file does not say it")
	}
}

// Compaction, checkpoint and letting-go requests think as the turn does,
// so the message cache (keyed on the thinking settings too) survives them.
func TestCompactionThinksAsTheTurn(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		m := &fakeModel{steps: []Response{
			keepCall("t1", map[string]any{"text": "Keep it.", "kind": "decision"}),
			says("noted"),
			says("nothing to drop"),
			says("## Goal\n- go on"),
		}}
		l, _ := marksLoop(t, m, filepath.Join(t.TempDir(), "h"+MarksExt), checkpoint)
		l.Think = 4000
		if _, err := l.turn(context.Background(), "go", nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := l.compact(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		if len(m.reqs) != 4 {
			t.Fatalf("checkpoint %v: %d requests", checkpoint, len(m.reqs))
		}
		for i, r := range m.reqs {
			if r.Thinking != m.reqs[0].Thinking || r.Thinking != l.Think || r.MaxTokens <= r.Thinking {
				t.Errorf("checkpoint %v: request %d thinks %d (max %d), the turn %d", checkpoint, i, r.Thinking, r.MaxTokens, m.reqs[0].Thinking)
			}
		}
	}
}
