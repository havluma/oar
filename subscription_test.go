package oar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Without a login in its file the subscription has no credentials, so
// First goes on to the next source; with one it signs the request as
// Claude Code, its line first in the system prompt.
func TestSubscriptionCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oar", "auth.json")
	if AuthFile(func(k string) string { return map[string]string{"OAR_AUTH_FILE": path}[k] }) != path {
		t.Error("OAR_AUTH_FILE")
	}
	s := NewSubscription(path)
	env := First(s, EnvKey("ANTHROPIC_API_KEY", func(string) string { return "k" }))
	if err := Has(s); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("no login: %v", err)
	}
	if Which(env) != "ANTHROPIC_API_KEY" {
		t.Errorf("no login, then the key: %q", Which(env))
	}

	later := time.Now().Add(time.Hour).UnixMilli()
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte(fmt.Sprintf(`{"anthropic":{"type":"oauth","access":"sk-ant-oat-a","refresh":"r","expires":%d}}`, later)), 0o600)
	s = NewSubscription(path)
	c := First(s, EnvKey("ANTHROPIC_API_KEY", func(string) string { return "k" }))
	if Which(c) != s.Name() {
		t.Errorf("the login first: %q", Which(c))
	}
	body := `{"model":"m","system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],"messages":[]}`
	req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", bytes.NewReader([]byte(body)))
	req.Header.Set("x-api-key", "left over")
	if err := c.Apply(req); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("authorization") != "Bearer sk-ant-oat-a" || req.Header.Get("x-api-key") != "" ||
		!strings.Contains(req.Header.Get("anthropic-beta"), "oauth-2025-04-20") || !strings.HasPrefix(req.Header.Get("user-agent"), "claude-cli/") {
		t.Errorf("headers %v", req.Header)
	}
	b, _ := io.ReadAll(req.Body)
	var got struct {
		System []struct{ Text string } `json:"system"`
	}
	_ = json.Unmarshal(b, &got)
	if len(got.System) != 2 || got.System[0].Text != claudeCodeIdentity || got.System[1].Text != "be brief" || req.ContentLength != int64(len(b)) {
		t.Errorf("body %s", b)
	}

	if had, err := Logout(context.Background(), path); !had || err != nil {
		t.Errorf("logout %v %v", had, err)
	}
	if err := Has(NewSubscription(path)); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("after logout: %v", err)
	}
}

// A lapsed token is refreshed under the file's lock and written back, the
// rest of the file kept; a fresh one is not; one another oar refreshed
// meanwhile is taken.
func TestSubscriptionRefresh(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["grant_type"] != "refresh_token" || b["refresh_token"] != "r1" || b["client_id"] != oauthClientID {
			t.Errorf("refresh body %v", b)
		}
		fmt.Fprint(w, `{"access_token":"sk-ant-oat-2","refresh_token":"r2","expires_in":3600}`)
	}))
	defer srv.Close()
	old := oauthTokenURL
	oauthTokenURL = srv.URL
	defer func() { oauthTokenURL = old }()

	path := filepath.Join(t.TempDir(), "auth.json")
	_ = os.WriteFile(path, []byte(`{"other":{"x":1},"anthropic":{"type":"oauth","access":"sk-ant-oat-1","refresh":"r1","expires":1,"extra":"kept"}}`), 0o600)
	s := NewSubscription(path)
	ctx := context.Background()
	tok, err := s.Token(ctx, false)
	if err != nil || tok != "sk-ant-oat-2" {
		t.Fatalf("token %q %v", tok, err)
	}
	var all map[string]map[string]any
	b, _ := os.ReadFile(path)
	_ = json.Unmarshal(b, &all)
	a := all["anthropic"]
	if a["access"] != "sk-ant-oat-2" || a["refresh"] != "r2" || a["extra"] != "kept" || all["other"] == nil {
		t.Errorf("auth file %s", b)
	}
	if exp := int64(a["expires"].(float64)); exp < time.Now().Add(50*time.Minute).UnixMilli() {
		t.Errorf("expires %d", exp)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Errorf("the lock stays: %v", err)
	}
	if tok, _ := s.Token(ctx, false); tok != "sk-ant-oat-2" || calls.Load() != 1 {
		t.Errorf("a fresh token is refreshed again: %q, %d calls", tok, calls.Load())
	}
	later := time.Now().Add(time.Hour).UnixMilli()
	_ = os.WriteFile(path, []byte(fmt.Sprintf(`{"anthropic":{"type":"oauth","access":"sk-ant-oat-other","refresh":"r3","expires":%d}}`, later)), 0o600)
	s.expires = 1
	if tok, err := s.Token(ctx, false); err != nil || tok != "sk-ant-oat-other" || calls.Load() != 1 {
		t.Errorf("another oar's refresh: %q %v, %d calls", tok, err, calls.Load())
	}
}

// Login: the browser comes back to the oar's own server with a code, the
// code is traded for tokens and they are kept in the oar's file.
func TestLoginBrowser(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		fmt.Fprint(w, `{"access_token":"sk-ant-oat-1","refresh_token":"r1","expires_in":3600}`)
	}))
	defer srv.Close()
	oldTok, oldAuth := oauthTokenURL, oauthAuthorizeURL
	oauthTokenURL, oauthAuthorizeURL = srv.URL, "https://example.invalid/authorize"
	defer func() { oauthTokenURL, oauthAuthorizeURL = oldTok, oldAuth }()

	path := filepath.Join(t.TempDir(), "auth.json")
	in, _ := io.Pipe() // nothing pasted
	browser := func(addr string) error {
		u, _ := url.Parse(addr)
		q := u.Query()
		if q.Get("client_id") != oauthClientID || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
			t.Errorf("authorize %s", addr)
		}
		go func() { // the person approves; the browser comes back
			resp, err := http.Get(q.Get("redirect_uri") + "?code=the-code&state=" + url.QueryEscape(q.Get("state")))
			if err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Login(ctx, LoginOptions{Path: path, In: in, Open: browser}); err != nil {
		t.Fatal(err)
	}
	if got["grant_type"] != "authorization_code" || got["code"] != "the-code" || got["code_verifier"] == "" || !strings.HasPrefix(got["redirect_uri"], "http://localhost:") {
		t.Errorf("token request %v", got)
	}
	if tok, err := NewSubscription(path).Token(ctx, false); err != nil || tok != "sk-ant-oat-1" || LoginExpires(path).IsZero() {
		t.Errorf("stored %q %v", tok, err)
	}
}

// Without a browser here the code Anthropic shows is pasted; a code of
// another sign-in is refused.
func TestLoginManual(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		fmt.Fprint(w, `{"access_token":"sk-ant-oat-1","refresh_token":"r1","expires_in":3600}`)
	}))
	defer srv.Close()
	old := oauthTokenURL
	oauthTokenURL = srv.URL
	defer func() { oauthTokenURL = old }()

	path := filepath.Join(t.TempDir(), "auth.json")
	in, paste := io.Pipe()
	out := &lineWatch{lines: make(chan string, 10)}
	go func() {
		for l := range out.lines {
			if i := strings.Index(l, "state="); i >= 0 {
				state, _, _ := strings.Cut(strings.Fields(l[i+6:])[0], "&")
				state, _ = url.QueryUnescape(state)
				fmt.Fprintf(paste, "pasted-code#%s\n", state)
				return
			}
		}
	}()
	if err := Login(context.Background(), LoginOptions{Path: path, In: in, Out: out, Manual: true}); err != nil {
		t.Fatal(err)
	}
	if got["code"] != "pasted-code" || got["redirect_uri"] != manualRedirect {
		t.Errorf("token request %v", got)
	}
	if err := Login(context.Background(), LoginOptions{Path: path, In: strings.NewReader("code#other-state\n"), Manual: true}); err == nil {
		t.Error("a foreign state was taken")
	}
}

type lineWatch struct{ lines chan string }

func (w *lineWatch) Write(p []byte) (int, error) {
	for _, l := range strings.Split(string(p), "\n") {
		w.lines <- l
	}
	return len(p), nil
}

func TestParseCode(t *testing.T) {
	for in, want := range map[string][2]string{
		"abc":    {"abc", ""},
		"abc#st": {"abc", "st"},
		"http://localhost:1/callback?code=c&state=s": {"c", "s"},
		"code=c&state=s": {"c", "s"},
	} {
		if c, s := parseCode(in); c != want[0] || s != want[1] {
			t.Errorf("%q: %q %q", in, c, s)
		}
	}
}
