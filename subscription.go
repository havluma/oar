package oar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Subscription is the oar's own Claude subscription login (Claude
// Pro/Max), kept in its auth file (AuthFile) by Login. As Credentials it
// signs each request with the login's access token, refreshed when due,
// and with what a subscription requires: Claude Code's headers and the
// line that opens its system prompt.
//
// Anthropic's terms may not allow a Claude subscription outside Claude
// Code: the account owner chooses it by logging in (see the README).
type Subscription struct {
	Path string // the auth file
	// Relogin is the command that signs in again, named in its errors
	// ("": "oar login").
	Relogin string

	mu              sync.Mutex
	loaded          bool
	access, refresh string
	expires         int64 // Unix milliseconds
}

// NewSubscription is the subscription login in the auth file path ("":
// AuthFile(os.Getenv)).
func NewSubscription(path string) *Subscription {
	if path == "" {
		path = AuthFile(os.Getenv)
	}
	return &Subscription{Path: path}
}

// relogin is the command that signs in again.
func (s *Subscription) relogin() string {
	if strings.TrimSpace(s.Relogin) != "" {
		return s.Relogin
	}
	return "oar login"
}

// Name says where the login is.
func (s *Subscription) Name() string { return "Claude subscription login in " + s.Path }

// A subscription is only served to Claude Code: its requests carry Claude
// Code's identity and betas.
const (
	claudeCodeVersion  = "2.1.322"
	claudeCodeIdentity = "You are Claude Code, Anthropic's official CLI for Claude."
	claudeCodeBetas    = "claude-code-20250219,oauth-2025-04-20"
)

// Apply signs req with the login (ErrNoCredentials when there is none),
// and on a Messages call puts Claude Code's line first in its system
// prompt.
func (s *Subscription) Apply(req *http.Request) error {
	tok, err := s.Token(req.Context(), false)
	if err != nil {
		return err
	}
	req.Header.Del("x-api-key")
	req.Header.Set("authorization", "Bearer "+tok)
	beta := claudeCodeBetas
	if b := req.Header.Get("anthropic-beta"); b != "" {
		beta = b + "," + beta
	}
	req.Header.Set("anthropic-beta", beta)
	req.Header.Set("user-agent", "claude-cli/"+claudeCodeVersion)
	req.Header.Set("x-app", "cli")
	if req.Body != nil && strings.HasSuffix(req.URL.Path, "/v1/messages") {
		return withIdentity(req)
	}
	return nil
}

// withIdentity puts Claude Code's line first in the system prompt of
// req's body.
func withIdentity(req *http.Request) error {
	b, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return err
	}
	var body map[string]any
	if json.Unmarshal(b, &body) == nil {
		system := []any{map[string]any{"type": "text", "text": claudeCodeIdentity}}
		switch v := body["system"].(type) {
		case string:
			if v != "" {
				system = append(system, map[string]any{"type": "text", "text": v})
			}
		case []any:
			system = append(system, v...)
		}
		body["system"] = system
		if out, err := json.Marshal(body); err == nil {
			b = out
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	req.ContentLength = int64(len(b))
	return nil
}

// Token is the access token, refreshed first when it is due (or force).
// Without a login in the file it is ErrNoCredentials.
func (s *Subscription) Token(ctx context.Context, force bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		c, err := readSub(s.Path)
		if err != nil {
			return "", err
		}
		s.access, s.refresh, s.expires, s.loaded = c.Access, c.Refresh, c.Expires, true
	}
	if !force && s.access != "" && !due(s.expires) {
		return s.access, nil
	}
	stale := s.access
	trace(ctx, Trace{Ev: "refresh"})
	began := time.Now()
	err := withFileLock(ctx, s.Path, func() error {
		// another oar may have refreshed it meanwhile
		all, err := readAuth(s.Path)
		if err != nil {
			return err
		}
		var c storedCred
		if raw, ok := all["anthropic"]; ok {
			_ = json.Unmarshal(raw, &c)
		}
		if c.Type != "oauth" {
			s.loaded = false
			return fmt.Errorf("%w: the oar's Claude login is gone (%s)", ErrNoCredentials, s.relogin())
		}
		if c.Access != "" && c.Access != stale && !due(c.Expires) {
			s.access, s.refresh, s.expires = c.Access, c.Refresh, c.Expires
			return nil
		}
		t, err := tokenRequest(ctx, map[string]string{"grant_type": "refresh_token", "client_id": oauthClientID, "refresh_token": c.Refresh})
		if err != nil {
			return fmt.Errorf("refreshing the oar's Claude login: %w; log in again (%s)", err, s.relogin())
		}
		if t.refresh == "" {
			t.refresh = c.Refresh
		}
		var keep map[string]any
		if json.Unmarshal(all["anthropic"], &keep) != nil || keep == nil {
			keep = map[string]any{}
		}
		keep["type"], keep["access"], keep["refresh"], keep["expires"] = "oauth", t.access, t.refresh, t.expires
		raw, _ := json.Marshal(keep)
		all["anthropic"] = raw
		if err := writeAuth(s.Path, all); err != nil {
			return fmt.Errorf("the Claude login was refreshed but could not be saved to %s: %w", s.Path, err)
		}
		s.access, s.refresh, s.expires = t.access, t.refresh, t.expires
		return nil
	})
	done := Trace{Ev: "refresh", Took: max(time.Since(began), time.Millisecond)}
	if err != nil {
		done.Err = err.Error()
	}
	trace(ctx, done)
	if err != nil {
		return "", err
	}
	return s.access, nil
}

// readSub reads the login from the auth file (ErrNoCredentials: none).
func readSub(path string) (storedCred, error) {
	all, err := readAuth(path)
	if errors.Is(err, os.ErrNotExist) {
		return storedCred{}, fmt.Errorf("%w: no Claude login in %s", ErrNoCredentials, path)
	}
	if err != nil {
		return storedCred{}, err
	}
	var c storedCred
	if raw, ok := all["anthropic"]; ok {
		_ = json.Unmarshal(raw, &c)
	}
	if c.Type != "oauth" || (c.Access == "" && c.Refresh == "") {
		return storedCred{}, fmt.Errorf("%w: no Claude login in %s", ErrNoCredentials, path)
	}
	return c, nil
}

// AuthFile is where the oar keeps its login: OAR_AUTH_FILE, else
// auth.json in its folder (Home). env reads the environment (os.Getenv;
// tests give their own).
func AuthFile(env func(string) string) string {
	if env == nil {
		env = os.Getenv
	}
	if f := env("OAR_AUTH_FILE"); f != "" {
		return f
	}
	return filepath.Join(Home(env), "auth.json")
}

// Home is the oar's own folder, which holds its login (auth.json) and the
// command's settings (config.json): OAR_HOME, else oar in the user's
// config folder (%AppData% on Windows, ~/Library/Application Support on
// macOS, $XDG_CONFIG_HOME or ~/.config elsewhere). env reads the
// environment (nil: os.Getenv).
func Home(env func(string) string) string {
	if env == nil {
		env = os.Getenv
	}
	if d := env("OAR_HOME"); d != "" {
		return d
	}
	dir := ""
	switch runtime.GOOS {
	case "windows":
		dir = env("APPDATA")
	case "darwin":
		if h := env("HOME"); h != "" {
			dir = filepath.Join(h, "Library", "Application Support")
		}
	default:
		dir = env("XDG_CONFIG_HOME")
		if h := env("HOME"); dir == "" && h != "" {
			dir = filepath.Join(h, ".config")
		}
	}
	if dir == "" {
		dir, _ = os.UserConfigDir()
	}
	return filepath.Join(dir, "oar")
}

// LoginExpires is when the stored login's access token runs out (it is
// refreshed by itself), zero when there is no login.
func LoginExpires(path string) time.Time {
	c, err := readSub(path)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(c.Expires)
}

// Logout removes the oar's stored Claude login from path. It says
// whether there was one.
func Logout(ctx context.Context, path string) (bool, error) {
	had := false
	err := withFileLock(ctx, path, func() error {
		all, err := readAuth(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, had = all["anthropic"]; !had {
			return nil
		}
		delete(all, "anthropic")
		return writeAuth(path, all)
	})
	return had, err
}

// storedCred is the login in the auth file.
type storedCred struct {
	Type    string `json:"type"` // oauth
	Access  string `json:"access,omitempty"`
	Refresh string `json:"refresh,omitempty"`
	Expires int64  `json:"expires,omitempty"` // Unix milliseconds
}

// storeCred puts c as the login in the auth file, keeping anything else
// in it.
func storeCred(ctx context.Context, path string, c map[string]any) error {
	return withFileLock(ctx, path, func() error {
		all, err := readAuth(path)
		if errors.Is(err, os.ErrNotExist) {
			all, err = map[string]json.RawMessage{}, nil
		}
		if err != nil {
			return err
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		all["anthropic"] = raw
		return writeAuth(path, all)
	})
}

// Anthropic's OAuth endpoints and Claude Code's client.
var (
	oauthAuthorizeURL = "https://claude.ai/oauth/authorize"
	oauthTokenURL     = "https://platform.claude.com/v1/oauth/token"
	oauthClientID     = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
)

// now is the clock (tests set it).
var now = time.Now

// due: a token that expires at exp (Unix ms) is to be refreshed now.
func due(exp int64) bool { return now().Add(time.Minute).UnixMilli() >= exp }

// tokens are what the token endpoint gave.
type tokens struct {
	access, refresh string
	expires         int64 // Unix ms, five minutes early
}

// tokenRequest posts to Anthropic's token endpoint (a code to trade, or a
// refresh).
func tokenRequest(ctx context.Context, body map[string]string) (tokens, error) {
	if body["grant_type"] == "refresh_token" && body["refresh_token"] == "" {
		return tokens{}, errors.New("no refresh token")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, _ := json.Marshal(body)
	r, err := http.NewRequestWithContext(ctx, "POST", oauthTokenURL, bytes.NewReader(b))
	if err != nil {
		return tokens{}, err
	}
	r.Header.Set("content-type", "application/json")
	r.Header.Set("accept", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return tokens{}, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != 200 {
		return tokens{}, fmt.Errorf("Anthropic answered %d: %s", resp.StatusCode, strings.TrimSpace(string(out)))
	}
	var t struct {
		Access    string  `json:"access_token"`
		Refresh   string  `json:"refresh_token"`
		ExpiresIn float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(out, &t); err != nil || t.Access == "" {
		return tokens{}, errors.New("Anthropic gave no token")
	}
	exp := now().Add(time.Duration(t.ExpiresIn*float64(time.Second)) - 5*time.Minute).UnixMilli()
	return tokens{access: t.Access, refresh: t.Refresh, expires: exp}, nil
}

// readAuth reads the auth file, one raw credential per provider.
func readAuth(path string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	all := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(b)) == 0 {
		return all, nil
	}
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\uFEFF")), &all); err != nil {
		return nil, fmt.Errorf("the oar's login file %s: %w", path, err)
	}
	return all, nil
}

// writeAuth writes the auth file (only its owner reads it), whole: a new
// file put in place, so a reader never sees half of it.
func writeAuth(path string, all map[string]json.RawMessage) error {
	out, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// withFileLock runs fn holding the lock on path: a folder path+".lock",
// taken over when it is older than 30 seconds (its holder is gone),
// waited for at most 30 seconds.
func withFileLock(ctx context.Context, path string, fn func() error) error {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock := path + ".lock"
	const stale = 30 * time.Second
	deadline := time.Now().Add(stale)
	wait := 10 * time.Millisecond
	for {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			break
		}
		if !os.IsExist(err) && !os.IsPermission(err) {
			return err
		}
		if fi, serr := os.Stat(lock); serr == nil && time.Since(fi.ModTime()) > stale {
			_ = os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the oar's login file %s stays locked (remove %s if no oar runs)", path, lock)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if wait < time.Second {
			wait *= 2
		}
	}
	defer os.Remove(lock)
	return fn()
}
