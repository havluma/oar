package oar

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// countMCP is an MCP server that counts its requests by method. Each
// initialize starts a session of its own; a request with a session it
// does not know gets 404 and is not run.
type countMCP struct {
	*httptest.Server
	mu       sync.Mutex
	got      map[string]int // method -> requests that were run
	refused  int            // requests with an unknown session
	sessions map[string]bool
	listFail int  // HTTP status of tools/list (0: it lists)
	empty    bool // tools/list gives no tools
	callFail int  // HTTP status of tools/call (0: it runs)
}

func newCountMCP(t *testing.T) *countMCP {
	t.Helper()
	c := &countMCP{got: map[string]int{}, sessions: map[string]bool{}}
	c.Server = httptest.NewServer(c)
	t.Cleanup(c.Close)
	return c
}

func (c *countMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var msg struct {
		ID     json.RawMessage
		Method string
	}
	if err := json.Unmarshal(b, &msg); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if msg.Method != "initialize" && !c.sessions[r.Header.Get("Mcp-Session-Id")] {
		c.refused++
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	c.got[msg.Method]++
	result := ""
	switch msg.Method {
	case "initialize":
		id := fmt.Sprintf("sess-%d", c.got["initialize"])
		c.sessions[id] = true
		w.Header().Set("Mcp-Session-Id", id)
		result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}`
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/list":
		if c.listFail != 0 {
			http.Error(w, "no list", c.listFail)
			return
		}
		result = `{"tools":[{"name":"search","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}]}`
		if c.empty {
			result = `{"tools":[]}`
		}
	case "tools/call":
		if c.callFail != 0 {
			http.Error(w, "no call", c.callFail)
			return
		}
		result = `{"content":[{"type":"text","text":"found it"}]}`
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(msg.ID)+`,"result":`+result+`}`)
}

// counts are the requests run so far: initialize, initialized, tools/list, tools/call.
func (c *countMCP) counts() [4]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return [4]int{c.got["initialize"], c.got["notifications/initialized"], c.got["tools/list"], c.got["tools/call"]}
}

// set changes the server under its lock.
func (c *countMCP) set(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

func (c *countMCP) server() MCPServer {
	return MCPServer{Name: "docs", URL: c.URL, Allow: []string{"search"}, Headers: map[string]string{"X-Ticket": "OAR_MCP_KEEP_TICKET"}}
}

// keepTurn is one turn of a new session with the server: its requests to
// the model and its trace.
func keepTurn(t *testing.T, c *countMCP, ticket string, more []Tool, steps ...Response) (*fakeModel, *tracer) {
	t.Helper()
	m, tr := &fakeModel{steps: append(steps, says("done"))}, &tracer{}
	s, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, Tools: more, Env: []string{"OAR_MCP_KEEP_TICKET=ticket-" + ticket}, MCP: []MCPServer{c.server()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(WithTrace(context.Background(), tr.on), "look", nil, nil); err != nil {
		t.Fatal(err)
	}
	return m, tr
}

// A second session's turn offers the same tool without one request to the
// server, and only the listing is in the trace.
func TestMCPListingKeptAcrossSessions(t *testing.T) {
	c := newCountMCP(t)
	m, tr := keepTurn(t, c, "a", nil)
	if got := toolNames(m.reqs[0].Tools); !slices.Contains(got, "docs_search") {
		t.Fatalf("first turn offered %v", got)
	}
	if got := tr.evs(); got != "mcp turn" || tr.all[0].Tool != "docs" || tr.all[0].Took <= 0 || tr.all[0].Err != "" {
		t.Errorf("first turn's steps %q: %+v", got, tr.all)
	}
	m, tr = keepTurn(t, c, "a", nil)
	if got := toolNames(m.reqs[0].Tools); !slices.Contains(got, "docs_search") {
		t.Errorf("second turn offered %v", got)
	}
	if got := tr.evs(); got != "turn" {
		t.Errorf("second turn's steps %q", got)
	}
	if got := c.counts(); got != [4]int{1, 1, 1, 0} {
		t.Errorf("requests after two turns %v, want one listing", got)
	}
	// the names taken are looked at every turn, not kept with the listing
	own := Tool{Def: ToolDef{Name: "docs_search", Description: "the caller's", InputSchema: schema(`{"type":"object"}`)}}
	m, _ = keepTurn(t, c, "a", []Tool{own})
	n := 0
	for _, d := range m.reqs[0].Tools {
		if d.Name == "docs_search" {
			n++
			if d.Description != "the caller's" {
				t.Errorf("the server's tool took the caller's name")
			}
		}
	}
	if n != 1 {
		t.Errorf("docs_search offered %d times", n)
	}
	m, _ = keepTurn(t, c, "a", nil)
	if got := toolNames(m.reqs[0].Tools); !slices.Contains(got, "docs_search") {
		t.Errorf("a name taken in one turn is gone in the next: %v", got)
	}
}

// Another header value never uses the listing of the first.
func TestMCPListingNotSharedByHeaders(t *testing.T) {
	c := newCountMCP(t)
	keepTurn(t, c, "a", nil)
	keepTurn(t, c, "b", nil)
	keepTurn(t, c, "\xff", nil) // not UTF-8: still a value of its own
	keepTurn(t, c, "\xfe", nil)
	if got := c.counts(); got[2] != 4 {
		t.Errorf("%d listings for four header values", got[2])
	}
}

// A listing that failed is asked for again at the next turn; its trace
// has the error without the header value.
func TestMCPListingFailureNotKept(t *testing.T) {
	c := newCountMCP(t)
	c.set(func() { c.listFail = http.StatusInternalServerError })
	m, tr := keepTurn(t, c, "a", nil)
	if got := toolNames(m.reqs[0].Tools); slices.Contains(got, "docs_search") {
		t.Errorf("a failed listing offered %v", got)
	}
	if tr.evs() != "mcp turn" || tr.all[0].Err != "mcp docs: unreachable (HTTP 500)" {
		t.Errorf("steps %+v", tr.all)
	}
	c.set(func() { c.listFail = 0 })
	m, _ = keepTurn(t, c, "a", nil)
	if got := toolNames(m.reqs[0].Tools); !slices.Contains(got, "docs_search") {
		t.Errorf("the turn after the failure offered %v", got)
	}
	if got := c.counts(); got[2] != 2 {
		t.Errorf("%d listings, want 2", got[2])
	}
}

// A listing with no tool to offer is asked for again at the next turn.
func TestMCPListingEmptyNotKept(t *testing.T) {
	c := newCountMCP(t)
	c.set(func() { c.empty = true })
	keepTurn(t, c, "a", nil)
	c.set(func() { c.empty = false })
	m, _ := keepTurn(t, c, "a", nil)
	if got := toolNames(m.reqs[0].Tools); !slices.Contains(got, "docs_search") {
		t.Errorf("the turn after an empty listing offered %v", got)
	}
}

// A call on a reused listing opens the connection first, once for all the
// turn's calls.
func TestMCPCallOnKeptListing(t *testing.T) {
	c := newCountMCP(t)
	keepTurn(t, c, "a", nil)
	m, _ := keepTurn(t, c, "a", nil, calls("", "t1", "docs_search", map[string]string{}), calls("", "t2", "docs_search", map[string]string{}))
	for i := 1; i <= 2; i++ {
		if r := lastResult(t, m, i); r.IsError || r.Content != "found it" {
			t.Errorf("call %d gave %q (error %v)", i, r.Content, r.IsError)
		}
	}
	if got := c.counts(); got != [4]int{2, 2, 1, 2} {
		t.Errorf("requests %v, want one more connection, no more listing, two calls", got)
	}
}

// keptTools are the server's tools for a turn, as mcpTools gives them.
func keptTools(t *testing.T, c *countMCP) []Tool {
	t.Helper()
	tools := mcpTools(context.Background(), []MCPServer{c.server()}, []string{"OAR_MCP_KEEP_TICKET=ticket-a"}, nil, func(s string) { t.Errorf("said %q", s) })
	if len(tools) != 1 {
		t.Fatalf("got %d tools", len(tools))
	}
	return tools
}

// together runs the tool n times at once; every result must be want.
func together(t *testing.T, tool Tool, n int, want string) {
	t.Helper()
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if r, err := tool.Run(context.Background(), json.RawMessage(`{}`)); err != nil || !strings.Contains(r, want) {
				t.Errorf("a call gave %q, %v", r, err)
			}
		})
	}
	wg.Wait()
}

// Calls at the same time on a reused listing open its connection once;
// when the server forgot the session they connect anew once, and each
// call is run once.
func TestMCPCallsTogether(t *testing.T) {
	c := newCountMCP(t)
	keptTools(t, c)
	tools := keptTools(t, c)
	together(t, tools[0], 2, "found it")
	if got := c.counts(); got != [4]int{2, 2, 1, 2} {
		t.Errorf("requests %v, want one connection for both calls", got)
	}
	c.set(func() { clear(c.sessions) })
	together(t, tools[0], 2, "found it")
	if got := c.counts(); got != [4]int{3, 3, 1, 4} {
		t.Errorf("requests %v, want one new connection and each call run once", got)
	}
}

// A call the server may have run is not asked again, nor one it refuses
// after the new connection too.
func TestMCPCallNotRepeated(t *testing.T) {
	c := newCountMCP(t)
	keptTools(t, c)
	tools := keptTools(t, c)
	c.set(func() { c.callFail = http.StatusInternalServerError })
	together(t, tools[0], 1, "mcp docs: unreachable (HTTP 500)")
	if got := c.counts(); got != [4]int{2, 2, 1, 1} {
		t.Errorf("requests %v, want one call", got)
	}
	c.set(func() { c.callFail = http.StatusNotFound })
	together(t, tools[0], 1, "mcp docs: unreachable (HTTP 404)")
	if got := c.counts(); got != [4]int{3, 3, 1, 3} {
		t.Errorf("requests %v, want one new connection and one more try", got)
	}
}
