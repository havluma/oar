package oar

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// event writes one server-sent event and flushes it.
func event(w http.ResponseWriter, data string) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	w.(http.Flusher).Flush()
}

const (
	evStart = `{"type":"message_start","message":{"usage":{"input_tokens":5}}}`
	evTool  = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu1","name":"write","input":{}}}`
	evPing  = `{"type":"ping"}`
	evEnd   = `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`
	evStop  = `{"type":"message_stop"}`
)

func evInput(s string) string {
	return fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, s)
}

// collect follows a call's traces.
type collect struct {
	mu sync.Mutex
	ev []Trace
}

func (c *collect) ctx() context.Context {
	return WithTrace(context.Background(), func(t Trace) { c.mu.Lock(); c.ev = append(c.ev, t); c.mu.Unlock() })
}

func (c *collect) count(ev string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.ev {
		if t.Ev == ev {
			n++
		}
	}
	return n
}

func (c *collect) first() (Trace, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.ev {
		if t.Ev == "first" {
			return t, true
		}
	}
	return Trace{}, false
}

func call(a *Anthropic, ctx context.Context, on func(Delta)) (Response, error) {
	return a.Stream(ctx, Request{Model: "m", MaxTokens: 100, Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "hi"}}}}}, on)
}

// A tool call whose input streams for much longer than the idle limit is
// not cancelled: every piece of its input is life, and its first piece is
// the first token.
func TestStreamLongToolInputIsNotIdle(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		event(w, evStart)
		event(w, evTool)
		event(w, evInput(`{"content":"`))
		for end := time.Now().Add(1100 * time.Millisecond); time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
			event(w, evInput("x"))
		}
		event(w, evInput(`"}`))
		event(w, evEnd)
		event(w, evStop)
	}))
	defer srv.Close()
	var c collect
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL, IdleTimeout: 150 * time.Millisecond}
	res, err := call(a, c.ctx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Errorf("%d calls", calls.Load())
	}
	if len(res.Message.Content) != 1 || !strings.HasPrefix(string(res.Message.Content[0].Input), `{"content":"xx`) {
		t.Errorf("response %+v", res)
	}
	if f, ok := c.first(); !ok || f.Took > 300*time.Millisecond {
		t.Errorf("first token %v %v (the tool call's input counts)", ok, f.Took)
	}
	if c.count("progress") == 0 {
		t.Error("no progress while the tool input streamed")
	}
}

// Pings keep a quiet answer alive.
func TestStreamPingsAreLife(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		event(w, evStart)
		for range 15 {
			time.Sleep(30 * time.Millisecond)
			event(w, evPing)
		}
		event(w, evTool)
		event(w, evInput(`{}`))
		event(w, evEnd)
		event(w, evStop)
	}))
	defer srv.Close()
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL, IdleTimeout: 150 * time.Millisecond}
	if _, err := call(a, context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

// An answer that goes quiet in its middle is asked once more; the stream's
// follower hears that it begins again.
func TestStreamIdleIsAskedAgainOnce(t *testing.T) {
	old := retryWait
	retryWait = time.Millisecond
	defer func() { retryWait = old }()
	for _, quiet := range []int32{1, 2} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("content-type", "text/event-stream")
			event(w, evStart)
			event(w, evTool)
			event(w, evInput(`{"a":`))
			if n <= quiet {
				<-r.Context().Done() // goes quiet
				return
			}
			event(w, evInput(`1}`))
			event(w, evEnd)
			event(w, evStop)
		}))
		var c collect
		var restarts atomic.Int32
		a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL, IdleTimeout: 100 * time.Millisecond}
		res, err := call(a, c.ctx(), func(d Delta) {
			if d.Restart {
				restarts.Add(1)
			}
		})
		srv.Close()
		if calls.Load() != 2 || restarts.Load() != 1 || c.count("retry") != 1 {
			t.Errorf("quiet %d: %d calls, %d restarts, %d retries", quiet, calls.Load(), restarts.Load(), c.count("retry"))
		}
		if quiet == 1 {
			if err != nil || string(res.Message.Content[0].Input) != `{"a":1}` || c.count("error") != 0 {
				t.Errorf("quiet once: %v %+v", err, res)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "sent nothing for 100ms") || c.count("error") != 1 {
			t.Errorf("quiet twice: %v (%d errors traced)", err, c.count("error"))
		}
	}
}

// One request may not take for ever, even while it streams; it is not
// asked again.
func TestStreamTotalCap(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		event(w, evStart)
		event(w, evTool)
		for r.Context().Err() == nil {
			time.Sleep(20 * time.Millisecond)
			event(w, evInput("x"))
		}
	}))
	defer srv.Close()
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL, IdleTimeout: 100 * time.Millisecond, MaxTime: 300 * time.Millisecond}
	_, err := call(a, context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "took longer than 300ms") || calls.Load() != 1 {
		t.Errorf("%v after %d calls", err, calls.Load())
	}
}

// The caller's own stop is not asked again.
func TestStreamCallerStopIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		event(w, evStart)
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL}
	_, err := call(a, ctx, nil)
	if err != context.DeadlineExceeded || calls.Load() != 1 {
		t.Errorf("%v after %d calls", err, calls.Load())
	}
}

// restartModel streams a piece, breaks off and begins again.
type restartModel struct{}

func (restartModel) Stream(_ context.Context, _ Request, on func(Delta)) (Response, error) {
	on(Delta{Text: "I wr"})
	on(Delta{Restart: true})
	on(Delta{Text: "Done."})
	return Response{Message: Message{Role: "assistant", Content: []Block{{Type: "text", Text: "Done."}}}, StopReason: "end_turn"}, nil
}

// A follower of the turn hears that an answer broke off and begins again.
func TestLoopTellsOfARestart(t *testing.T) {
	l := &loop{Model: restartModel{}, ModelID: "m", Log: &Log{Path: File(t.TempDir(), "c1")}}
	var ev events
	final, err := l.turn(context.Background(), "go", nil, ev.add)
	if err != nil || final != "Done." {
		t.Fatalf("final %q, %v", final, err)
	}
	if got := ev.kinds(); got != "message_start text message_end message_start text message_end" || ev.list[2].Stop != "retry" {
		t.Errorf("events: %s %+v", got, ev.list[2])
	}
}

// An answer whose connection drops in its middle is asked once more too.
func TestStreamDroppedIsAskedAgain(t *testing.T) {
	old := retryWait
	retryWait = time.Millisecond
	defer func() { retryWait = old }()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		event(w, evStart)
		event(w, evTool)
		if calls.Add(1) == 1 {
			return // the stream ends without message_stop
		}
		event(w, evInput(`{}`))
		event(w, evEnd)
		event(w, evStop)
	}))
	defer srv.Close()
	var restarts atomic.Int32
	a := &Anthropic{Auth: fixedKey("k"), BaseURL: srv.URL}
	res, err := call(a, context.Background(), func(d Delta) {
		if d.Restart {
			restarts.Add(1)
		}
	})
	if err != nil || calls.Load() != 2 || restarts.Load() != 1 || res.StopReason != "tool_use" {
		t.Errorf("%v after %d calls, %d restarts", err, calls.Load(), restarts.Load())
	}
}

// A tool block cut off by a restart does not swallow the new answer's text.
func TestFenceFilterRestarts(t *testing.T) {
	var text strings.Builder
	f := &fenceFilter{on: func(d Delta) { text.WriteString(d.Text) }}
	f.add(Delta{Text: "```tool\n{\"name\":"})
	f.add(Delta{Restart: true})
	f.add(Delta{Text: "Hello."})
	f.flush()
	if text.String() != "Hello." {
		t.Errorf("streamed %q", text.String())
	}
}
