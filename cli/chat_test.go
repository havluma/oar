package cli

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/havluma/carrier/input"
	"github.com/havluma/carrier/term"
	"github.com/havluma/oar"
)

// A pipe is read plainly: a line at a time, the last one with no newline, then the end.
func TestPlainLines(t *testing.T) {
	ta := newApp(t, "a\r\nb")
	c := ta.newChat("oar", "box.json")
	for _, want := range []string{"a", "b"} {
		if s, err := c.readLine("> "); s != want || err != nil {
			t.Errorf("got %q, %v; want %q", s, err, want)
		}
	}
	if _, err := c.readLine("> "); err != io.EOF {
		t.Errorf("want the end, got %v", err)
	}
	if got := ta.err.String(); got != "> > > " {
		t.Errorf("prompts %q", got)
	}
}

// A question on a pipe: the next line answers, an empty one takes the suggestion.
func TestPlainAsk(t *testing.T) {
	ta := newApp(t, "blue\n\n")
	c := ta.newChat("oar", "box.json")
	q := oar.Question{Text: "Colour?", Why: "to paint", Default: "red"}
	for _, want := range []string{"blue", "red"} {
		if got, err := c.ask(q); got != want || err != nil {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	}
	if _, err := c.ask(q); err == nil {
		t.Error("the input ended: no answer")
	}
	if !strings.Contains(ta.err.String(), "\n? Colour?\n  (to paint; suggested: red)\n> ") {
		t.Errorf("the question: %q", ta.err.String())
	}
}

// buf is what the terminal shows, safe to read while the loop writes.
type buf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *buf) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buf) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// screen is the terminal chat with a fake terminal: events in, text out.
type screen struct {
	t    *testing.T
	ui   *chatUI
	ev   chan term.Event
	out  *buf
	file string
	end  chan error
}

func newScreen(t *testing.T, turn func(context.Context, string) error, onErr func(error)) *screen {
	t.Helper()
	s := &screen{t: t, ev: make(chan term.Event, 64), out: &buf{}, file: filepath.Join(t.TempDir(), "box.json"), end: make(chan error, 1)}
	s.ui = newChatUI(s.ev, s.out, 80, "oar", s.file)
	go func() { s.end <- s.ui.run(context.Background(), turn, onErr) }()
	return s
}

func (s *screen) typed(text string) {
	for _, r := range text {
		s.ev <- term.Rune(r, 0)
	}
}
func (s *screen) send()    { s.ev <- term.Key(term.CodeEnter, term.ModCtrl) }
func (s *screen) newLine() { s.ev <- term.Key(term.CodeEnter, 0) }

func (s *screen) waitFor(want string) {
	s.t.Helper()
	for i := 0; i < 400; i++ {
		if strings.Contains(s.out.String(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatalf("never saw %q on the screen: %q", want, s.out.String())
}

// quit presses Ctrl+C until the loop ends (while a turn still runs it only stops it).
func (s *screen) quit() error {
	s.t.Helper()
	for i := 0; i < 400; i++ {
		s.ev <- term.Rune('c', term.ModCtrl)
		select {
		case err := <-s.end:
			return err
		case <-time.After(5 * time.Millisecond):
		}
	}
	s.t.Fatal("the loop did not end")
	return nil
}

func TestTerminalTurns(t *testing.T) {
	var mu sync.Mutex
	var got []string
	var s *screen
	s = newScreen(t, func(ctx context.Context, p string) error {
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
		s.ui.say("oar", "answer to "+p)
		return nil
	}, nil)
	s.typed("first")
	s.newLine() // Enter is a new line, it does not send
	s.typed("line")
	s.send()
	s.waitFor("answer to first\r\n  line")
	s.typed("second")
	s.send()
	s.waitFor("answer to second")
	if err := s.quit(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, "|") != "first\nline|second" {
		t.Errorf("turns %q", got)
	}
	if !strings.Contains(s.out.String(), "from you") {
		t.Errorf("what was sent is shown: %q", s.out.String())
	}
}

func TestTerminalStop(t *testing.T) {
	started := make(chan struct{})
	s := newScreen(t, func(ctx context.Context, p string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}, func(err error) { t.Errorf("a stopped turn is not an error: %v", err) })
	s.typed("long")
	s.send()
	<-started
	s.waitFor("working…")
	s.ev <- term.Rune('c', term.ModCtrl) // stops the turn
	s.waitFor("stopped")
	if err := s.quit(); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalFailedTurn(t *testing.T) {
	var s *screen
	s = newScreen(t, func(ctx context.Context, p string) error { return errors.New("model is down") },
		func(err error) { s.ui.note("oar: " + err.Error()) })
	s.typed("x")
	s.send()
	s.waitFor("oar: model is down")
	if err := s.quit(); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalAsk(t *testing.T) {
	answers := make(chan string, 2)
	var s *screen
	s = newScreen(t, func(ctx context.Context, p string) error {
		for range 2 {
			a, err := s.ui.ask("\n? colour?\n")
			if err != nil {
				return err
			}
			answers <- a
		}
		return nil
	}, nil)
	s.typed("go")
	s.send()
	s.waitFor("? colour?")
	s.send() // empty: the suggestion
	if a := <-answers; a != "" {
		t.Errorf("empty answer: %q", a)
	}
	s.typed("blue")
	// the second question is asked (printed, then handed to the loop) before the answer is sent
	for i := 0; i < 400 && strings.Count(s.out.String(), "? colour?") < 2; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	s.send()
	if a := <-answers; a != "blue" {
		t.Errorf("answer: %q", a)
	}
	if err := s.quit(); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalDrafts(t *testing.T) {
	s := newScreen(t, func(context.Context, string) error { return nil }, nil)
	s.typed("later")
	s.ev <- term.Rune('s', term.ModCtrl)
	if err := s.quit(); err != nil {
		t.Fatal(err)
	}
	if saved, ok := input.Load(s.file); !ok || len(saved.Drafts) != 1 || saved.Drafts[0] != "later" {
		t.Errorf("drafts are kept: %+v %v", saved, ok)
	}
}

func TestTerminalExitAndEnd(t *testing.T) {
	s := newScreen(t, func(context.Context, string) error { return nil }, nil)
	s.typed("exit")
	s.send()
	select {
	case err := <-s.end:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exit does not end the chat")
	}
	s = newScreen(t, func(context.Context, string) error { return nil }, nil)
	s.ev <- term.Event{Type: term.ClosedEvent}
	select {
	case err := <-s.end:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a closed input does not end the chat")
	}
}
