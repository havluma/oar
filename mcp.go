package oar

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MCPServer is an MCP server whose read-only tools a session is offered
// (Config.MCP), spoken to over Streamable HTTP. A tool is offered, as
// <Name>_<tool>, only when Allow names it and the server marks it
// readOnlyHint; every other tool is skipped.
type MCPServer struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	// Headers are sent with every request: header name -> the NAME of the
	// environment variable that holds its value. The value is read at the
	// start of every turn from the session's Config.Env (the last NAME=
	// entry wins), else from this process's environment, so sessions side
	// by side each send their own; it is never logged, nor shown in a
	// tool result or error.
	Headers map[string]string `json:"headers,omitempty"`
	// Allow names the server's tools that may be offered.
	Allow []string `json:"allow,omitempty"`
}

const (
	mcpMax     = 8 << 10          // bytes of a tool result at most
	mcpTimeout = 10 * time.Second // a whole listing, or a whole call
	mcpVersion = "2025-06-18"
	mcpKeep    = time.Hour // how long a listing is used again
)

// mcpName is a tool name the model accepts.
var mcpName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// mcpHTTP follows no redirect: Go would send the headers along, even to another host.
var mcpHTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// mcpTools are the MCP tools for a turn: of each server, those it allows
// and marks read-only (a name in taken is skipped). A server that fails
// offers none, and say gets one line why: the turn goes on. A header
// value is read from env (the session's, last entry wins), else from
// this process's environment. A listing of the last hour (mcpKeep) is
// used again, with no request until a tool of it is called.
func mcpTools(ctx context.Context, servers []MCPServer, env []string, taken []string, say func(string)) []Tool {
	var out []Tool
	for _, s := range servers {
		c := &mcpConn{srv: s, hdr: map[string]string{}}
		for h, name := range s.Headers {
			c.hdr[h] = mcpEnv(env, name)
		}
		key, gen := c.key(), 0
		found, ok := mcpListings.get(key, time.Now())
		if !ok {
			began := time.Now()
			var err error
			found, err = c.list(ctx)
			t := Trace{Ev: "mcp", Tool: s.Name, Took: max(time.Since(began), time.Millisecond)}
			if err != nil {
				t.Err = c.line(err)
			}
			trace(ctx, t)
			if err != nil {
				say(t.Err)
				continue
			}
			if len(found) > 0 { // none: the server may still be starting, ask again next turn
				mcpListings.put(key, found, time.Now())
			}
			gen = 1 // the listing opened the connection
		}
		link := newMCPLink(*c, gen)
		var t []Tool
		for _, f := range found {
			if name := s.Name + "_" + f.name; !slices.Contains(taken, name) {
				t = append(t, link.tool(name, f))
			}
		}
		for _, x := range t {
			taken = append(taken, x.Def.Name)
		}
		out = append(out, t...)
	}
	return out
}

// mcpFound is a tool a server listed that may be offered: allowed, marked
// read-only, with a name the model accepts.
type mcpFound struct {
	name, desc string // as the server has them
	in         json.RawMessage
}

// mcpStore keeps the listings of this process, for all its sessions, each
// for mcpKeep.
type mcpStore struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]mcpListing
}

type mcpListing struct {
	at    time.Time
	found []mcpFound // never changed
}

var mcpListings mcpStore

func (k *mcpStore) get(key [sha256.Size]byte, now time.Time) ([]mcpFound, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	l, ok := k.m[key]
	return l.found, ok && now.Sub(l.at) < mcpKeep
}

// put keeps found, and drops the listings that are too old.
func (k *mcpStore) put(key [sha256.Size]byte, found []mcpFound, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[[sha256.Size]byte]mcpListing{}
	}
	for o, l := range k.m {
		if now.Sub(l.at) >= mcpKeep {
			delete(k.m, o)
		}
	}
	k.m[key] = mcpListing{now, found}
}

// key is what a listing of c is kept under: a hash of the server's name,
// URL and Allow and of its headers, each value hashed on its own first.
func (c *mcpConn) key() [sha256.Size]byte {
	hdr := map[string][sha256.Size]byte{}
	for h, v := range c.hdr {
		hdr[h] = sha256.Sum256([]byte(v))
	}
	b, _ := json.Marshal([]any{c.srv.Name, c.srv.URL, c.srv.Allow, hdr}) // a map's keys are sorted
	return sha256.Sum256(b)
}

// mcpLink is the connection to a server that the tools of one turn share.
// It opens at the first call, when the listing did not open it.
type mcpLink struct {
	mcpConn               // the server and its headers, never changed
	hold    chan struct{} // one place: who has it reads or opens conn
	conn    mcpConn
	gen     int // how many times conn was opened; 0: not yet
}

func newMCPLink(c mcpConn, gen int) *mcpLink {
	return &mcpLink{mcpConn: mcpConn{srv: c.srv, hdr: c.hdr}, hold: make(chan struct{}, 1), conn: c, gen: gen}
}

// open is the connection opened after the seen-th time: the one there is,
// or a new one. Calls at the same time open it once.
func (l *mcpLink) open(ctx context.Context, seen int) (mcpConn, int, error) {
	select {
	case l.hold <- struct{}{}:
		defer func() { <-l.hold }()
	case <-ctx.Done():
		return mcpConn{}, 0, unreachable(ctx)
	}
	if l.gen > seen {
		return l.conn, l.gen, nil
	}
	c := l.mcpConn
	if err := c.hello(ctx); err != nil {
		return c, l.gen, err
	}
	l.conn = c
	l.gen++
	return c, l.gen, nil
}

// mcpEnv is the value of name in env (the last entry wins), else in this
// process's environment.
func mcpEnv(env []string, name string) string {
	for _, kv := range slices.Backward(env) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v
		}
	}
	return os.Getenv(name)
}

// toolEnv is what the commands of a session of cfg see: its env without
// KeyEnvs, nor the variables that hold an MCP header value (a command's
// output reaches the model).
func toolEnv(cfg Config) []string {
	env := withoutKeys(cfg.Env)
	out := env[:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		keep := true
		for _, s := range cfg.MCP {
			for _, h := range s.Headers {
				if strings.EqualFold(name, h) {
					keep = false
				}
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

// mcpConn is one server as a turn speaks to it.
type mcpConn struct {
	srv     MCPServer
	hdr     map[string]string // header -> its value
	session string            // Mcp-Session-Id, when the server gave one
	version string            // the protocol version it answered
	ids     *atomic.Int64     // the last JSON-RPC id, shared by the session's calls
}

// hello starts a session with the server.
func (c *mcpConn) hello(ctx context.Context) error {
	var init struct{ ProtocolVersion string }
	hello := map[string]any{"protocolVersion": mcpVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "oar", "version": "1"}}
	if err := c.rpc(ctx, "initialize", hello, &init); err != nil {
		return err
	}
	c.version = init.ProtocolVersion
	return c.rpc(ctx, "notifications/initialized", nil, nil)
}

// list starts a session and lists the tools that may be offered.
func (c *mcpConn) list(ctx context.Context) ([]mcpFound, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	if err := c.hello(ctx); err != nil {
		return nil, err
	}
	var out []mcpFound
	cursor := ""
	for range 20 { // pages
		var res struct {
			Tools []struct {
				Name, Description string
				InputSchema       json.RawMessage
				Annotations       struct{ ReadOnlyHint bool }
			}
			NextCursor string
		}
		params := struct {
			Cursor string `json:"cursor,omitempty"`
		}{cursor}
		if err := c.rpc(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			if !t.Annotations.ReadOnlyHint || !slices.Contains(c.srv.Allow, t.Name) ||
				!mcpName.MatchString(c.srv.Name+"_"+t.Name) {
				continue
			}
			out = append(out, mcpFound{t.Name, t.Description, t.InputSchema})
		}
		if cursor = res.NextCursor; cursor == "" {
			break
		}
	}
	return out, nil
}

// tool is the server's tool f as an oar tool called name: each call is a
// tools/call, and every failure a one-line result.
func (l *mcpLink) tool(name string, f mcpFound) Tool {
	in := f.in
	if len(in) == 0 {
		in = schema(`{"type":"object"}`)
	}
	return Tool{Def: ToolDef{Name: name, Description: f.desc, InputSchema: in}, Run: func(ctx context.Context, input json.RawMessage) (string, error) {
		return l.call(ctx, f.name, input), nil
	}}
}

// call runs the tool over the turn's connection. Only when the server no
// longer knows the session (HTTP 404 to a request that names one: it ran
// nothing) does it connect anew and ask once more.
func (l *mcpLink) call(ctx context.Context, tool string, input json.RawMessage) string {
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	c, gen, err := l.open(ctx, 0)
	if err != nil {
		return l.line(err)
	}
	out, err := c.call(ctx, tool, input)
	var status mcpStatus
	if c.session != "" && errors.As(err, &status) && status == http.StatusNotFound {
		if c, _, err = l.open(ctx, gen); err == nil {
			out, err = c.call(ctx, tool, input)
		}
	}
	if err != nil {
		return l.line(err)
	}
	return out
}

// call is one tools/call; it never changes the turn's connection.
func (c mcpConn) call(ctx context.Context, tool string, input json.RawMessage) (string, error) {
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	var res struct {
		Content []struct{ Type, Text string }
		IsError bool
	}
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": tool, "arguments": input}, &res); err != nil {
		return "", err
	}
	var parts []string
	for _, p := range res.Content {
		if p.Type == "text" {
			parts = append(parts, p.Text)
		}
	}
	out := c.hide(strings.Join(parts, "\n"))
	if res.IsError {
		out = fmt.Sprintf("mcp %s: the tool failed: %s", c.srv.Name, out)
	}
	if len(out) > mcpMax {
		out = out[:runeStart(out, mcpMax)] + "\n[cut at 8 KB: ask for less]"
	}
	return out, nil
}

// line is err as one line, without a header value.
func (c *mcpConn) line(err error) string {
	return c.hide(strings.Join(strings.Fields(fmt.Sprintf("mcp %s: %v", c.srv.Name, err)), " "))
}

// hide takes every header value out of s.
func (c *mcpConn) hide(s string) string {
	for _, v := range c.hdr {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[hidden]")
		}
	}
	return s
}

// rpc sends one JSON-RPC message; with out it is a request whose result
// goes there (a JSON or an SSE answer), without it a notification.
func (c *mcpConn) rpc(ctx context.Context, method string, params, out any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if c.ids == nil {
		c.ids = new(atomic.Int64)
	}
	var id int64
	if out != nil {
		id = c.ids.Add(1)
		msg["id"] = id
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.srv.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("bad url")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for h, v := range c.hdr {
		req.Header.Set(h, v)
	}
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	if c.version != "" {
		req.Header.Set("MCP-Protocol-Version", c.version)
	}
	resp, err := mcpHTTP.Do(req)
	if err != nil {
		return unreachable(ctx)
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		c.session = s
	}
	if resp.StatusCode/100 != 2 {
		return mcpStatus(resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	answer, err := mcpAnswer(resp, strconv.FormatInt(id, 10))
	if err != nil {
		if ctx.Err() != nil {
			return unreachable(ctx)
		}
		return err
	}
	if answer.Error != nil {
		return fmt.Errorf("error %d: %s", answer.Error.Code, answer.Error.Message)
	}
	if err := json.Unmarshal(answer.Result, out); err != nil {
		return errors.New("a bad answer")
	}
	return nil
}

// mcpStatus is the HTTP status of a server that refused a request.
type mcpStatus int

func (s mcpStatus) Error() string { return fmt.Sprintf("unreachable (HTTP %d)", int(s)) }

func unreachable(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("unreachable (timeout)")
	}
	return errors.New("unreachable")
}

type mcpReply struct {
	ID     json.RawMessage
	Result json.RawMessage
	Error  *struct {
		Code    int
		Message string
	}
}

// mcpAnswer is the reply to request id in resp: its JSON body, or the
// first SSE event that answers id.
func mcpAnswer(resp *http.Response, id string) (mcpReply, error) {
	var r mcpReply
	answers := func(b []byte) bool {
		r = mcpReply{}
		return json.Unmarshal(b, &r) == nil && string(r.ID) == id && (r.Result != nil || r.Error != nil)
	}
	body := io.LimitReader(resp.Body, 8<<20)
	if t, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); t != "text/event-stream" {
		b, err := io.ReadAll(body)
		if err == nil && answers(b) {
			return r, nil
		}
		return r, errors.New("a bad answer")
	}
	sc := bufio.NewScanner(body)
	sc.Buffer(nil, 8<<20)
	var data []byte
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if d, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(append(data, strings.TrimPrefix(d, " ")...), '\n')
			continue
		}
		if line == "" && len(data) > 0 {
			if answers(data) {
				return r, nil
			}
			data = nil
		}
	}
	return r, errors.New("no answer")
}
