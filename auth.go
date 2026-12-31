package oar

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// Credentials authorize a request to a model's API. A driver asks them to
// Apply themselves to each request it sends and never knows where a key
// lives: in a keyring, the environment, or anywhere else a caller plugs in.
type Credentials interface {
	// Apply sets what authorizes req (a header). It returns an error that
	// is ErrNoCredentials when it has nothing to give.
	Apply(req *http.Request) error
	// Name says where they come from, for people; never the secret.
	Name() string
}

// ErrNoCredentials: a source has no credentials to give.
var ErrNoCredentials = errors.New("no credentials")

// ErrNoKey: no Anthropic API key from any source.
var ErrNoKey = errors.New("no Anthropic API key")

// Key is an API key from one place, sent in one header.
type Key struct {
	// From names the place ("ANTHROPIC_API_KEY", "keyring anthropic").
	From string
	// Get finds the key; "" or an error is none.
	Get func() (string, error)
	// Header is where the key goes: "x-api-key" (Anthropic), or
	// "authorization", which sends it as a bearer token.
	Header string
}

// Name is From.
func (k Key) Name() string { return k.From }

// Apply sets the key's header, or says it has none.
func (k Key) Apply(req *http.Request) error {
	if k.Get == nil {
		return fmt.Errorf("%w: %s", ErrNoCredentials, k.From)
	}
	v, err := k.Get()
	v = strings.TrimSpace(v)
	if err != nil || v == "" {
		return fmt.Errorf("%w: nothing in %s", ErrNoCredentials, k.From)
	}
	if strings.EqualFold(k.Header, "authorization") {
		v = "Bearer " + v
	}
	req.Header.Set(k.Header, v)
	return nil
}

// EnvKey is Anthropic's API key from the variable name, read with env
// (os.Getenv, or a session's own).
func EnvKey(name string, env func(string) string) Key {
	return Key{From: name, Header: "x-api-key", Get: func() (string, error) { return env(name), nil }}
}

// First tries each source in turn: the first that has credentials
// authorizes the request.
func First(sources ...Credentials) Credentials { return first(sources) }

type first []Credentials

func (f first) Apply(req *http.Request) error {
	var tried []string
	for _, c := range f {
		if c == nil {
			continue
		}
		err := c.Apply(req)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrNoCredentials) {
			return err
		}
		tried = append(tried, c.Name())
	}
	return fmt.Errorf("%w (tried %s)", ErrNoCredentials, strings.Join(tried, ", "))
}

func (f first) Name() string {
	var n []string
	for _, c := range f {
		if c != nil {
			n = append(n, c.Name())
		}
	}
	return strings.Join(n, ", then ")
}

// Has reports whether c has credentials to give now (nothing is sent).
func Has(c Credentials) error { return hasCtx(context.Background(), c) }

// hasCtx is Has with ctx (its trace sees a login refreshed meanwhile).
func hasCtx(ctx context.Context, c Credentials) error {
	if c == nil {
		return ErrNoKey
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://check.invalid/", nil)
	return c.Apply(req)
}

// Which is the name of the source that gives the credentials now, "" when
// none does.
func Which(c Credentials) string {
	if f, ok := c.(first); ok {
		for _, s := range f {
			if s != nil && Has(s) == nil {
				return Which(s)
			}
		}
		return ""
	}
	if Has(c) != nil {
		return ""
	}
	return c.Name()
}

// KeyEnvs are the variables of model API keys: the commands the tools run
// never get them (a command's output reaches the model).
var KeyEnvs = []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "AZURE_OPENAI_API_KEY"}

// WithoutKeys is env (nil: this process's) without KeyEnvs: what the
// commands the tools run may see.
func WithoutKeys(env []string) []string { return withoutKeys(env) }

// withoutKeys is env (nil: this process's) without KeyEnvs.
func withoutKeys(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		keep := true
		for _, k := range KeyEnvs {
			if strings.EqualFold(name, k) {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}
