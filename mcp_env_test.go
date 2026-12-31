package oar

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// A header value comes from the session's Config.Env (the last KEY=VALUE
// wins), else from this process's: sessions side by side in one process
// each send their own, on the listing and on every call.
func TestMCPHeaderSessionEnv(t *testing.T) {
	t.Setenv("OAR_MCP_TEST_TICKET", "ticket-proc")
	var mu sync.Mutex
	got := map[string][]string{} // path -> the tickets it was sent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], r.Header.Get("X-Guide-Ticket"))
		mu.Unlock()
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
			result = `{"content":[{"type":"text","text":"found it"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(msg.ID)+`,"result":`+result+`}`)
	}))
	defer srv.Close()
	sessions := []struct {
		path string
		env  []string
		want string
	}{
		{"/a", []string{"OAR_MCP_TEST_TICKET=old", "OAR_MCP_TEST_TICKET=ticket-A"}, "ticket-A"},
		{"/b", []string{"OAR_MCP_TEST_TICKET=ticket-B"}, "ticket-B"},
		{"/c", []string{"OTHER=x"}, "ticket-proc"},
	}
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := &fakeModel{steps: []Response{calls("", "t1", "docs_search", map[string]string{}), says("done")}}
			srvs := []MCPServer{{Name: "docs", URL: srv.URL + s.path, Allow: []string{"search"},
				Headers: map[string]string{"X-Guide-Ticket": "OAR_MCP_TEST_TICKET"}}}
			sess, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, Env: s.env, MCP: srvs})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := sess.Turn(context.Background(), "look", nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	for _, s := range sessions {
		if len(got[s.path]) < 4 { // initialize, initialized, tools/list, tools/call
			t.Errorf("%s got %d requests, want 4", s.path, len(got[s.path]))
		}
		for i, v := range got[s.path] {
			if v != s.want {
				t.Errorf("%s request %d sent ticket %q, want %q", s.path, i, v, s.want)
			}
		}
	}
}

// The bash tool never sees a variable that holds an MCP header value,
// from the session's Config.Env or from this process's; others it sees.
func TestMCPHeaderEnvNotInBash(t *testing.T) {
	t.Setenv("OAR_MCP_TEST_TICKET", "ticket-proc")
	t.Setenv("OAR_MCP_TEST_OTHER", "kept")
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for name, env := range map[string][]string{
		"session": append(os.Environ(), "OAR_MCP_TEST_TICKET=ticket-A"),
		"process": nil,
	} {
		t.Run(name, func(t *testing.T) {
			m := &fakeModel{steps: []Response{
				calls("", "t1", "bash", map[string]string{"command": "echo \"[$OAR_MCP_TEST_TICKET] [$OAR_MCP_TEST_OTHER]\""}),
				says("done"),
			}}
			srvs := []MCPServer{{Name: "docs", URL: down.URL, Allow: []string{"search"},
				Headers: map[string]string{"X-Guide-Ticket": "OAR_MCP_TEST_TICKET"}}}
			sess, err := Open(context.Background(), Config{Dir: t.TempDir(), Client: m, Env: env, MCP: srvs})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sess.Turn(context.Background(), "look", nil, nil); err != nil {
				t.Fatal(err)
			}
			if r := lastResult(t, m, 1); r.IsError || strings.TrimSpace(r.Content) != "[] [kept]" {
				t.Errorf("bash gave %q (error %v), want %q", r.Content, r.IsError, "[] [kept]")
			}
		})
	}
}
