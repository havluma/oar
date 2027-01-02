package oar

import (
	"context"
	"time"
)

// Trace is one step of a turn as its caller may follow it (WithTrace):
// what the oar is doing and how long it took, never what was said and
// never a secret. Only the fields of its kind are set.
//
//	turn      the turn's message is in the conversation (it begins)
//	request   Model, Bytes (the request's body), Try: a model call is sent
//	headers   Status, Took (since the request): the model began its answer
//	first     Took: the first piece of the answer streamed (time to first token;
//	          text, thinking, a tool call or its input)
//	progress  more of the stream came, pings too (at most once a second)
//	retry     Status (0: no answer) or Err, Wait: the call is tried again
//	          (Try 0 and Err also when the answer broke off while it streamed)
//	done      Took, Usage, Stop: the answer is whole
//	error     Took, Err: the call failed
//	refresh   Took, Err: the Claude login was refreshed (Took 0: it begins)
//	compact   Took, Err: the conversation was compacted (Took 0: it begins)
//	tool      Tool, Took, Err (its error, if any): a tool ran (Took 0: it begins)
//	check     Tool, Took, Err: the check program ran before a tool
//	mcp       Tool (the server's name), Took, Err: an MCP server's tools were listed
//	          (none when the listing kept from before was used)
type Trace struct {
	Ev     string
	Model  string
	Bytes  int
	Try    int
	Status int
	Took   time.Duration
	Wait   time.Duration
	Tool   string
	Usage  Usage
	Stop   string
	Err    string
}

type traceKey struct{}

// WithTrace is ctx with fn following the steps of what runs with it
// (Session.Turn, Open, Ask, a Model's Stream). fn must be quick, and safe
// to call from another goroutine.
func WithTrace(ctx context.Context, fn func(Trace)) context.Context {
	return context.WithValue(ctx, traceKey{}, fn)
}

// TraceOf is ctx's follower (WithTrace), nil when it has none: a runner that runs a turn
// elsewhere (an oar process of its own) passes the turn's steps to it.
func TraceOf(ctx context.Context) func(Trace) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(traceKey{}).(func(Trace))
	return fn
}

// trace gives t to ctx's follower, if it has one.
func trace(ctx context.Context, t Trace) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(traceKey{}).(func(Trace)); ok && fn != nil {
		fn(t)
	}
}
