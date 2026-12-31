package oar

import (
	"bufio"
	"bytes"
	"context"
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
)

// mcpName is a tool name the model accepts.
var mcpName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// mcpHTTP follows no redirect: Go would send the headers along, even to another host.
var mcpHTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// mcpTools are the MCP tools for a turn: of each server, those it allows
// and marks read-only (a name in taken is skipped). A server that fails
// offers none, and say gets one line why: the turn goes on. A header
// value is read from env (the session's, last entry wins), else from
// this process's environment.
func mcpTools(ctx context.Context, servers []MCPServer, env []string, taken []string, say func(string)) []Tool {
	var out []Tool
	for _, s := range servers {
		c := &mcpConn{srv: s, hdr: map[string]string{}}
		for h, name := range s.Headers {
			c.hdr[h] = mcpEnv(env, name)
		}
		t, err := c.list(ctx, taken)
		if err != nil {
			say(c.line(err))
			continue
		}
		for _, x := range t {
			taken = append(taken, x.Def.Name)
		}
		out = append(out, t...)
	}
	return out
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

// list starts a session and lists the tools to offer.
func (c *mcpConn) list(ctx context.Context, taken []string) ([]Tool, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	var init struct{ ProtocolVersion string }
	hello := map[string]any{"protocolVersion": mcpVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "oar", "version": "1"}}
	if err := c.rpc(ctx, "initialize", hello, &init); err != nil {
		return nil, err
	}
	c.version = init.ProtocolVersion
	if err := c.rpc(ctx, "notifications/initialized", nil, nil); err != nil {
		return nil, err
	}
	var out []Tool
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
			name := c.srv.Name + "_" + t.Name
			if !t.Annotations.ReadOnlyHint || !slices.Contains(c.srv.Allow, t.Name) ||
				!mcpName.MatchString(name) || slices.Contains(taken, name) {
				continue
			}
			out = append(out, c.tool(name, t.Name, t.Description, t.InputSchema))
		}
		if cursor = res.NextCursor; cursor == "" {
			break
		}
	}
	return out, nil
}

// tool is the server's tool as an oar tool: each call is a tools/call,
// and every failure a one-line result.
func (c *mcpConn) tool(name, tool, desc string, in json.RawMessage) Tool {
	if len(in) == 0 {
		in = schema(`{"type":"object"}`)
	}
	cc := *c // a call never changes the turn's connection
	return Tool{Def: ToolDef{Name: name, Description: desc, InputSchema: in}, Run: func(ctx context.Context, input json.RawMessage) (string, error) {
		return cc.call(ctx, tool, input), nil
	}}
}

func (c mcpConn) call(ctx context.Context, tool string, input json.RawMessage) string {
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	var res struct {
		Content []struct{ Type, Text string }
		IsError bool
	}
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": tool, "arguments": input}, &res); err != nil {
		return c.line(err)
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
	return out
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
		return fmt.Errorf("unreachable (HTTP %d)", resp.StatusCode)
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
