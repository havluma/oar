package oar

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// LoginOptions is how Login talks to the person signing in.
type LoginOptions struct {
	// Path is the auth file the login goes to ("": AuthFile(Env)).
	Path string
	Env  func(string) string // nil: os.Getenv
	// Out shows the address to open and what to do; In is where a pasted
	// code (or the address the browser ended at) is read from.
	Out io.Writer
	In  io.Reader
	// Open opens the address in a browser (nil, or an error: the person
	// opens it from Out).
	Open func(url string) error
	// Manual: no browser here (a machine without one, over ssh): sign in
	// on any machine and paste the code Anthropic shows.
	Manual bool
}

// The address Anthropic sends the browser back to: a small server here
// (any port on this machine is accepted; this one first), or, signing in
// elsewhere, Anthropic's own page showing the code to paste.
const (
	callbackPort   = 53692
	callbackPath   = "/callback"
	manualRedirect = "https://platform.claude.com/oauth/code/callback"
	oauthScopes    = "org:create_api_key user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"
)

// Login signs the oar in to a Claude subscription (Claude Pro/Max): the
// person approves it in the browser, and the login is kept in the auth
// file (refreshed by itself from then on; see Subscription).
func Login(ctx context.Context, o LoginOptions) error {
	if o.Env == nil {
		o.Env = os.Getenv
	}
	if o.Path == "" {
		o.Path = AuthFile(o.Env)
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	verifier, challenge, err := pkce()
	if err != nil {
		return err
	}
	redirect := manualRedirect
	var codes <-chan callbackResult
	if !o.Manual {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", callbackPort))
		if err != nil {
			ln, err = net.Listen("tcp", "127.0.0.1:0")
		}
		if err != nil {
			o.Manual = true // no server here: the code is pasted
		} else {
			defer ln.Close()
			redirect = fmt.Sprintf("http://localhost:%d%s", ln.Addr().(*net.TCPAddr).Port, callbackPath)
			codes = serveCallback(ln, verifier)
		}
	}
	q := url.Values{
		"code":                  {"true"},
		"client_id":             {oauthClientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirect},
		"scope":                 {oauthScopes},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {verifier},
	}
	addr := oauthAuthorizeURL + "?" + q.Encode()

	fmt.Fprintf(o.Out, "Sign in to Anthropic (Claude Pro/Max) at:\n\n  %s\n\n", addr)
	if o.Manual {
		fmt.Fprint(o.Out, "Then paste the code Anthropic shows: ")
	} else {
		if o.Open != nil && o.Open(addr) == nil {
			fmt.Fprintln(o.Out, "(opened in your browser)")
		}
		fmt.Fprintln(o.Out, "Waiting for the browser... (if it runs on another machine, paste the address it ends at here)")
	}

	pasted := make(chan string, 1)
	if o.In != nil {
		go func() {
			line, _ := bufio.NewReader(o.In).ReadString('\n')
			pasted <- strings.TrimSpace(line)
		}()
	}
	var code, state string
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-codes:
		if r.err != nil {
			return r.err
		}
		code, state = r.code, verifier
	case in := <-pasted:
		code, state = parseCode(in)
		if state == "" {
			state = verifier
		}
		if state != verifier {
			return errors.New("the pasted code is from another sign-in (its state differs); try again")
		}
	}
	if code == "" {
		return errors.New("no code came back from the sign-in")
	}
	fmt.Fprintln(o.Out, "Signing in...")
	t, err := tokenRequest(ctx, map[string]string{
		"grant_type": "authorization_code", "client_id": oauthClientID,
		"code": code, "state": state, "redirect_uri": redirect, "code_verifier": verifier,
	})
	if err != nil {
		return fmt.Errorf("signing in: %w", err)
	}
	return storeCred(ctx, o.Path, map[string]any{"type": "oauth", "access": t.access, "refresh": t.refresh, "expires": t.expires})
}

// pkce is a PKCE verifier and its S256 challenge.
func pkce() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// parseCode reads what the person pasted: the address the browser ended
// at, "code#state" as Anthropic shows it, or the code alone.
func parseCode(in string) (code, state string) {
	in = strings.TrimSpace(in)
	if u, err := url.Parse(in); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Query().Get("code"), u.Query().Get("state")
	}
	if c, s, ok := strings.Cut(in, "#"); ok {
		return c, s
	}
	if strings.Contains(in, "code=") {
		v, _ := url.ParseQuery(in)
		return v.Get("code"), v.Get("state")
	}
	return in, ""
}

type callbackResult struct {
	code string
	err  error
}

// serveCallback answers the browser coming back to ln and sends on what
// it brought (one result).
func serveCallback(ln net.Listener, state string) <-chan callbackResult {
	out := make(chan callbackResult, 1)
	send := func(r callbackResult) {
		select {
		case out <- r:
		default:
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("content-type", "text/html; charset=utf-8")
		switch {
		case q.Get("error") != "":
			msg := strings.TrimSpace(q.Get("error") + ": " + q.Get("error_description"))
			fmt.Fprintf(w, "<p>The sign-in failed: %s</p>", html.EscapeString(msg))
			send(callbackResult{err: errors.New("the sign-in failed: " + msg)})
		case q.Get("state") != state:
			w.WriteHeader(400)
			fmt.Fprint(w, "<p>This sign-in is not the one the oar started.</p>")
		case q.Get("code") == "":
			w.WriteHeader(400)
			fmt.Fprint(w, "<p>No code came back.</p>")
		default:
			fmt.Fprint(w, "<p>The oar is signed in to Anthropic. You can close this tab.</p>")
			send(callbackResult{code: q.Get("code")})
		}
	})
	go func() { _ = http.Serve(ln, mux) }()
	return out
}
