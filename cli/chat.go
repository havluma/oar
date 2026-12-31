package cli

// The chat: how a person and the oar talk in a loop (oar run --chat, and
// commands built on the oar, such as vessel talk). On a terminal it is the carrier's: an input box at the bottom
// (Enter is a new line, Ctrl+Enter sends, history, drafts, select, copy and
// paste), what is said scrolling above it, a spinner while a turn runs, and
// Ctrl+C stopping the turn. Anywhere else (a pipe, a file) it reads plain lines
// and prints plain text, as it always did.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/havluma/carrier/input"
	"github.com/havluma/carrier/msg"
	"github.com/havluma/carrier/spinner"
	"github.com/havluma/carrier/term"
	"github.com/havluma/oar"
)

type chat struct {
	a    *app
	in   *bufio.Reader // plain lines
	from string        // who answers
	file string        // where the box keeps its text and drafts (in the oar's folder)
	ui   *chatUI       // set while the terminal loop runs
}

func (a *app) newChat(from, boxFile string) *chat {
	return &chat{a: a, in: bufio.NewReader(a.in), from: from, file: filepath.Join(oar.Home(a.env), boxFile)}
}

// say shows what the oar answers.
func (c *chat) say(text string) {
	if c.ui != nil {
		c.ui.say(c.from, text)
		return
	}
	fmt.Fprintln(c.a.out, text)
}

// note shows a line about the work (a tool call, an error).
func (c *chat) note(line string) {
	if c.ui != nil {
		c.ui.note(line)
		return
	}
	fmt.Fprintln(c.a.errOut, line)
}

// ask puts a question of the oar to the person and gives the answer (the
// suggestion when the answer is empty).
func (c *chat) ask(q oar.Question) (string, error) {
	def := q.Default
	text := fmt.Sprintf("\n? %s\n  (%s; suggested: %s)\n", q.Text, q.Why, orNone(def))
	if c.ui != nil {
		s, err := c.ui.ask(text)
		if err != nil {
			return "", err
		}
		return orDefault(s, def), nil
	}
	fmt.Fprint(c.a.errOut, text)
	line, err := c.readLine("> ")
	if err != nil {
		return "", errors.New("no answer: the input ended")
	}
	return orDefault(line, def), nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func orDefault(s, def string) string {
	if s = strings.TrimSpace(s); s != "" {
		return s
	}
	return def
}

// readLine shows prompt and reads a line from a pipe or file; io.EOF when the
// input ends.
func (c *chat) readLine(prompt string) (string, error) {
	fmt.Fprint(c.a.errOut, prompt)
	s, err := c.in.ReadString('\n')
	if err == io.EOF && s != "" {
		err = nil
	}
	return strings.TrimRight(s, "\r\n"), err
}

// loop takes what is typed, a turn at a time, until an empty line, "exit" or
// "quit" (on a terminal: Ctrl+C in an empty box), or the input ends. A turn
// that fails with the context still alive goes to onErr (nil: not said).
func (c *chat) loop(ctx context.Context, turn func(context.Context, string) error, onErr func(error)) error {
	if t := c.openTerminal(); t != nil {
		defer t.Close()
		return c.ui.run(ctx, turn, onErr)
	}
	for {
		line, err := c.readLine("> ")
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		p := strings.TrimSpace(line)
		if p == "" || p == "exit" || p == "quit" {
			return nil
		}
		if err := turn(ctx, p); err != nil {
			if ctx.Err() != nil {
				return err
			}
			if onErr != nil {
				onErr(err)
			}
		}
	}
}

// openTerminal starts the terminal loop's screen when a person types on the
// real terminal (stdin and stdout both); nil otherwise.
func (c *chat) openTerminal() *term.Term {
	if f, ok := c.a.in.(*os.File); !ok || f != os.Stdin || !c.a.stdinIsTerminal {
		return nil
	}
	t, err := term.Open()
	if err != nil {
		return nil
	}
	w, _ := t.Size()
	c.ui = newChatUI(t.Events(), t, w, c.from, c.file)
	return t
}

// chatUI is the chat on a terminal. Its loop (run) is the one goroutine that
// reads keys and draws the box; the turn runs in another and says things
// through say and note, which take the lock.
type chatUI struct {
	ev   <-chan term.Event
	file string
	from string

	mu      sync.Mutex // the region, the box and the width
	region  *term.Region
	box     *input.Box
	w       int
	turnCtx context.Context // the turn that runs (for ask)

	sp   *spinner.Spinner
	asks chan chan string
}

const busyText = "working… · Ctrl+C stops"

func newChatUI(ev <-chan term.Event, out io.Writer, width int, from, file string) *chatUI {
	u := &chatUI{ev: ev, file: file, from: from, w: width, region: term.NewRegion(out, width),
		box: input.NewBox(), sp: spinner.New(spinner.Swell), asks: make(chan chan string)}
	var clip string // copy and cut keep their text here; the terminal's own paste works as well
	u.box.Prompt = term.Paint("› ", term.Bold+";"+term.Cyan)
	// Enter is a new line, Enter on an empty last line or Ctrl+Enter speaks
	// (carrier's default before it made one Enter speak).
	u.box.Keys = input.KeyMap{Send: "ctrl+enter"}
	u.box.BusyText = busyText
	u.box.Copy = func(s string) error { clip = s; return nil }
	u.box.Paste = func() (string, error) { return clip, nil }
	return u
}

func (u *chatUI) print(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.region.Print(s)
}

func (u *chatUI) say(from, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.region.Print(msg.Terminal(msg.Message{Kind: msg.Tell, From: from, Text: text}, max(u.w-1, 20), true))
}

func (u *chatUI) note(line string) { u.print(term.Paint(line, term.Dim)) }

// ask shows a question and waits for the answer typed in the box (empty is
// allowed); it ends when the turn is stopped.
func (u *chatUI) ask(text string) (string, error) {
	u.mu.Lock()
	ctx := u.turnCtx
	u.mu.Unlock()
	if ctx == nil {
		return "", errors.New("no answer: nothing is running")
	}
	u.print(text)
	reply := make(chan string, 1)
	select {
	case u.asks <- reply:
	case <-ctx.Done():
		return "", errors.New("no answer: stopped")
	}
	select {
	case s := <-reply:
		return s, nil
	case <-ctx.Done():
		return "", errors.New("no answer: stopped")
	}
}

func (u *chatUI) draw() {
	u.mu.Lock()
	defer u.mu.Unlock()
	lines, row, col := u.box.Lines(u.w)
	u.region.Draw(lines, row, col)
}

// run is the loop: keys in, the box drawn, the turn started and stopped, the
// drafts kept. While nothing happens nothing runs (the spinner ticks only
// during a turn).
func (u *chatUI) run(ctx context.Context, turn func(context.Context, string) error, onErr func(error)) error {
	var (
		cancel  = func() {}
		done    chan error // the running turn's end; nil: none runs
		queue   []string   // typed while a turn ran
		answer  chan string
		stopped bool
		save    <-chan time.Time
		saved   input.Saved
	)
	if s, ok := input.Load(u.file); ok {
		u.box.Restore(s)
		saved = s
	}
	flush := func() {
		u.mu.Lock()
		s := u.box.Saved()
		u.mu.Unlock()
		if !s.Equal(saved) && input.Save(u.file, s) == nil {
			saved = s
		}
	}
	defer func() {
		u.mu.Lock()
		u.region.Clear()
		u.mu.Unlock()
	}()
	begin := func(p string) {
		var tctx context.Context
		tctx, cancel = context.WithCancel(ctx)
		done, stopped = make(chan error, 1), false
		u.mu.Lock()
		u.turnCtx = tctx
		u.box.Busy = true
		u.sp.Start()
		u.box.Spin = u.sp.Frame()
		u.mu.Unlock()
		go func(d chan error) { d <- turn(tctx, p) }(done)
	}
	finish := func() { // stop the turn and wait for it
		cancel()
		if done != nil {
			<-done
		}
	}
	for {
		u.draw()
		select {
		case e := <-u.ev:
			switch e.Type {
			case term.ResizeEvent:
				u.mu.Lock()
				u.w = e.W
				u.region.SetWidth(e.W)
				u.mu.Unlock()
				continue
			case term.ClosedEvent:
				finish()
				return nil
			}
			u.mu.Lock()
			act, text := u.box.Handle(e)
			u.mu.Unlock()
			switch act {
			case input.Quit:
				flush()
				return nil
			case input.Cancel:
				stopped = true
				queue = nil
				cancel()
				u.mu.Lock()
				u.box.Say("stopping…")
				u.mu.Unlock()
			case input.Send:
				if answer != nil {
					u.say("you", orDefault(text, "(the suggestion)"))
					answer <- text
					answer = nil
					u.mu.Lock()
					u.box.AllowEmpty, u.box.BusyText = false, busyText
					u.mu.Unlock()
					break
				}
				if text == "exit" || text == "quit" {
					flush()
					finish()
					return nil
				}
				u.say("you", text)
				if done != nil {
					queue = append(queue, text)
				} else {
					begin(text)
				}
			}
			u.mu.Lock()
			if save == nil && u.box.Changed() {
				save = time.After(600 * time.Millisecond) // a key never waits for the disk
			}
			u.mu.Unlock()
		case <-u.sp.C():
			u.mu.Lock()
			u.sp.Tick()
			u.box.Spin = u.sp.Frame()
			u.mu.Unlock()
		case r := <-u.asks:
			answer = r
			u.mu.Lock()
			u.box.AllowEmpty, u.box.BusyText = true, "your answer: Ctrl+Enter sends (empty: the suggestion) · Ctrl+C stops"
			u.mu.Unlock()
		case err := <-done:
			cancel()
			done, answer = nil, nil
			u.mu.Lock()
			u.turnCtx = nil
			u.box.Busy, u.box.Spin, u.box.AllowEmpty, u.box.BusyText = false, "", false, busyText
			u.sp.Stop()
			u.mu.Unlock()
			switch {
			case err == nil:
			case ctx.Err() != nil:
				return err
			case stopped:
				u.note("stopped")
			case onErr != nil:
				onErr(err)
			}
			if len(queue) > 0 && !stopped {
				p := queue[0]
				queue = queue[1:]
				begin(p)
			}
		case <-save:
			save = nil
			flush()
		case <-ctx.Done():
			finish()
			return ctx.Err()
		}
	}
}
