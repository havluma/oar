package oar

import (
	"fmt"
	"os"
	"strings"
)

// The ways the oar's own credentials for Anthropic are chosen (OwnAuth).
const (
	AuthAuto  = ""      // the API key when it is set, else the Claude login
	AuthKey   = "key"   // only the API key in ANTHROPIC_API_KEY
	AuthLogin = "login" // only the oar's own Claude login (Login)
)

// OwnAuth are the oar's own credentials for Anthropic, as a program that
// uses nothing else picks them: choice AuthKey is the API key in
// ANTHROPIC_API_KEY, AuthLogin the Claude login in AuthFile(env), and
// AuthAuto the key when it is set (someone set it on purpose), else the
// login. Which names the one a request uses. env reads the environment
// (nil: os.Getenv). A caller with its own order builds it with First.
func OwnAuth(choice string, env func(string) string) (Credentials, error) {
	if env == nil {
		env = os.Getenv
	}
	key := EnvKey("ANTHROPIC_API_KEY", env)
	login := NewSubscription(AuthFile(env))
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case AuthAuto, "auto":
		return First(key, login), nil
	case AuthKey:
		return key, nil
	case AuthLogin:
		return login, nil
	}
	return nil, fmt.Errorf("auth %q: choose %s or %s (or nothing: the key when it is set, else the login)", choice, AuthLogin, AuthKey)
}
