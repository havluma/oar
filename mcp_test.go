package oar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const mcpSecret = "s3cret-mcp-value"

// fakeMCP is an MCP server over Streamable HTTP: it answers in JSON, or
// in SSE (a notification event first) when sse is set; callFail makes
// tools/call answer 500.
func fakeMCP(t *testing.T, sse, callFail bool) *httptest.Server {
	t.Helper()
	tools := `[
		{"name":"search","description":"Search.","inputSchema":{"type":"object","properties":{"q":{"type":"string"}}},"annotations":{"readOnlyHint":true}},
		{"name":"big","description":"Big.","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
		{"name":"echo","description":"Echo the auth.","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
		{"name":"delete","description":"Delete.","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false}},
		{"name":"peek","description":"Not allowed.","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
		{"name":"nohint","description":"No hint.","inputSchema":{"type":"object"}}]`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+mcpSecret {
			http.Error(w, "no auth", http.StatusUnauthorized)
			return
		}
		if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !strings.Contains(r.Header.Get("Accept"), "application/json") {
			http.Error(w, "bad accept", http.StatusNotAcceptable)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     json.RawMessage
			Method string
			Params struct{ Name string }
		}
		if err := json.Unmarshal(b, &msg); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if msg.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "sess-1" {
			http.Error(w, "no session", http.StatusBadRequest)
			return
		}
		result := ""
		switch msg.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-1")
			result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":` + tools + `}`
		case "tools/call":
			if callFail {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			text := "found it"
			switch msg.Params.Name {
			case "big":
				text = strings.Repeat("x", 20<<10)
			case "echo":
				text = "you sent " + r.Header.Get("Authorization")
			}
			q, _ := json.Marshal(text)
			result = `{"content":[{"type":"text","text":` + string(q) + `}]}`
		default:
			result = `{}`
		}
		reply := `{"jsonrpc":"2.0","id":` + string(msg.ID) + `,"result":` + result + `}`
		if sse {
			var c bytes.Buffer
			if err := json.Compact(&c, []byte(reply)); err != nil {
				t.Errorf("bad reply: %v", err)
			}
			reply = c.String() // one data: line
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", reply)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
}

func mcpServer(name, url string) MCPServer {
	return MCPServer{Name: name, URL: url, Headers: map[string]string{"Authorization": "OAR_MCP_TEST_AUTH"},
		Allow: []string{"search", "big", "echo", "delete", "nohint"}}
}

// Only allowed read-only tools are offered; they run (JSON and SSE
// answers), a big result is cut at 8 KB, and the header value from the env
// is sent but never in a result or the conversation file.
func TestMCPTools(t *testing.T) {
	t.Setenv("OAR_MCP_TEST_AUTH", "Bearer "+mcpSecret)
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprintf("sse=%v", sse), func(t *testing.T) {
			srv := fakeMCP(t, sse, false)
			defer srv.Close()
			m := &fakeModel{steps: []Response{
				calls("", "t1", "docs_search", map[string]string{"q": "x"}),
				calls("", "t2", "docs_big", map[string]string{}),
				calls("", "t3", "docs_echo", map[string]string{}),
				says("done"),
			}}
			file := File(t.TempDir(), "c")
			s, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, File: file, MCP: []MCPServer{mcpServer("docs", srv.URL)}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Turn(context.Background(), "look it up", nil, nil); err != nil {
				t.Fatal(err)
			}
			got := toolNames(m.reqs[0].Tools)
			for _, want := range []string{"docs_search", "docs_big", "docs_echo", "bash"} {
				if !slices.Contains(got, want) {
					t.Errorf("%s not offered: %v", want, got)
				}
			}
			for _, not := range []string{"docs_delete", "docs_peek", "docs_nohint"} {
				if slices.Contains(got, not) {
					t.Errorf("%s offered: %v", not, got)
				}
			}
			if r := lastResult(t, m, 1); r.IsError || r.Content != "found it" {
				t.Errorf("search gave %q (error %v)", r.Content, r.IsError)
			}
			big := lastResult(t, m, 2)
			if big.IsError || len(big.Content) > 8<<10+100 || !strings.HasPrefix(big.Content, strings.Repeat("x", 8<<10)) || !strings.Contains(big.Content, "[cut at 8 KB") {
				t.Errorf("big gave %d bytes, ends %q", len(big.Content), big.Content[max(0, len(big.Content)-40):])
			}
			echo := lastResult(t, m, 3)
			if echo.IsError || echo.Content != "you sent [hidden]" {
				t.Errorf("echo gave %q", echo.Content)
			}
			for i, req := range m.reqs {
				b, _ := json.Marshal(req)
				if strings.Contains(string(b), mcpSecret) {
					t.Errorf("request %d holds the header value", i)
				}
			}
			if b, _ := os.ReadFile(file); strings.Contains(string(b), mcpSecret) {
				t.Errorf("the conversation file holds the header value")
			}
		})
	}
}

// A server that is down, answers 500 or a JSON-RPC error offers no tools,
// with one line in the conversation file; the turn goes on.
func TestMCPServerDown(t *testing.T) {
	t.Setenv("OAR_MCP_TEST_AUTH", "Bearer "+mcpSecret)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	fails := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer fails.Close()
	rpcErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"no"}}`)
	}))
	defer rpcErr.Close()
	good := fakeMCP(t, false, false)
	defer good.Close()
	m := &fakeModel{}
	file := File(t.TempDir(), "c")
	s, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, File: file, MCP: []MCPServer{
		mcpServer("down", down.URL), mcpServer("fails", fails.URL), mcpServer("rpc", rpcErr.URL), mcpServer("good", good.URL)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "hi", nil, nil); err != nil {
		t.Fatalf("the turn failed: %v", err)
	}
	got := toolNames(m.reqs[0].Tools)
	if !slices.Contains(got, "good_search") {
		t.Errorf("the good server's tool is missing: %v", got)
	}
	for _, n := range got {
		if strings.HasPrefix(n, "down_") || strings.HasPrefix(n, "fails_") || strings.HasPrefix(n, "rpc_") {
			t.Errorf("a failing server offered %s", n)
		}
	}
	b, _ := os.ReadFile(file)
	for _, want := range []string{"mcp down: unreachable", "mcp fails: unreachable (HTTP 500)", "mcp rpc: error -32601: no"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the conversation file has no %q:\n%s", want, b)
		}
	}
	if strings.Contains(string(b), mcpSecret) {
		t.Errorf("the conversation file holds the header value")
	}
}

// A call that fails is a one-line result, not an error.
func TestMCPCallFails(t *testing.T) {
	t.Setenv("OAR_MCP_TEST_AUTH", "Bearer "+mcpSecret)
	srv := fakeMCP(t, true, true)
	defer srv.Close()
	m := &fakeModel{steps: []Response{calls("", "t1", "docs_search", map[string]string{"q": "x"}), says("ok")}}
	s, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, MCP: []MCPServer{mcpServer("docs", srv.URL)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(context.Background(), "look", nil, nil); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(t, m, 1); r.IsError || r.Content != "mcp docs: unreachable (HTTP 500)" {
		t.Errorf("the failed call gave %q (error %v)", r.Content, r.IsError)
	}
	// and a server gone between listing and calling
	c := newMCPLink(mcpConn{srv: mcpServer("gone", srv.URL), hdr: map[string]string{"Authorization": "Bearer " + mcpSecret}}, 1)
	srv.Close()
	if got := c.call(context.Background(), "search", nil); got != "mcp gone: unreachable" {
		t.Errorf("a gone server gave %q", got)
	}
}

// A redirect is not followed: the header value never goes to the place
// it points at, and the call is an unreachable line.
func TestMCPNoRedirect(t *testing.T) {
	var got atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Guide-Tools-Key") != "" {
			got.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"moved"}]}}`)
	}))
	defer other.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	c := newMCPLink(mcpConn{srv: MCPServer{Name: "redir", URL: redir.URL}, hdr: map[string]string{"X-Guide-Tools-Key": mcpSecret}}, 1)
	if r := c.call(context.Background(), "search", nil); r != "mcp redir: unreachable (HTTP 307)" {
		t.Errorf("a redirect gave %q", r)
	}
	if got.Load() {
		t.Errorf("the header value went to the redirect target")
	}
}

// Every request of a session has its own JSON-RPC id, also two calls of
// the same tool.
func TestMCPCallIDs(t *testing.T) {
	var mu sync.Mutex
	var ids []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.Unmarshal(b, &msg); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		result := `{}`
		switch msg.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"search","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}]}`
		case "tools/call":
			mu.Lock()
			ids = append(ids, string(msg.ID))
			mu.Unlock()
			result = `{"content":[{"type":"text","text":"found it"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(msg.ID)+`,"result":`+result+`}`)
	}))
	defer srv.Close()
	tools := mcpTools(context.Background(), []MCPServer{{Name: "docs", URL: srv.URL, Allow: []string{"search"}}}, nil, nil, func(s string) { t.Errorf("said %q", s) })
	if len(tools) != 1 {
		t.Fatalf("got %d tools", len(tools))
	}
	for range 2 {
		if r, err := tools[0].Run(context.Background(), json.RawMessage(`{}`)); err != nil || r != "found it" {
			t.Errorf("the call gave %q, %v", r, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Errorf("tools/call ids %v, want two distinct", ids)
	}
}

// A call that takes too long is a timeout line.
func TestMCPCallTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	ctx, cancel := context.WithTimeout(context.Background(), 1)
	defer cancel()
	<-ctx.Done()
	c := newMCPLink(mcpConn{srv: MCPServer{Name: "slow", URL: srv.URL}}, 1)
	if got := c.call(ctx, "x", nil); got != "mcp slow: unreachable (timeout)" {
		t.Errorf("a slow server gave %q", got)
	}
}

// A listing is used again for an hour, then asked for anew; one too old
// does not stay in the process.
func TestMCPListingAge(t *testing.T) {
	c := newCountMCP(t)
	older := func(d time.Duration) {
		mcpListings.mu.Lock()
		defer mcpListings.mu.Unlock()
		for k, l := range mcpListings.m {
			l.at = l.at.Add(-d)
			mcpListings.m[k] = l
		}
	}
	keptTools(t, c)
	older(59 * time.Minute)
	keptTools(t, c)
	if got := c.counts(); got[2] != 1 {
		t.Errorf("%d listings within the hour, want 1", got[2])
	}
	older(time.Minute)
	keptTools(t, c)
	if got := c.counts(); got[2] != 2 {
		t.Errorf("%d listings after the hour, want 2", got[2])
	}
	older(time.Hour)
	keptTools(t, newCountMCP(t))
	mcpListings.mu.Lock()
	defer mcpListings.mu.Unlock()
	if n := len(mcpListings.m); n != 1 {
		t.Errorf("%d listings kept, want only the new one", n)
	}
}
