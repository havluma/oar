package oar

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// OwnAuth: an explicit choice wins; without one the API key when it is
// set, else the Claude login; Which names the one used.
func TestOwnAuth(t *testing.T) {
	home := t.TempDir()
	vars := map[string]string{"OAR_HOME": home}
	env := func(k string) string { return vars[k] }
	loginName := NewSubscription(filepath.Join(home, "auth.json")).Name()

	// nothing at all: no credentials, and the error names both places
	c, err := OwnAuth("", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := Has(c); !errors.Is(err, ErrNoCredentials) || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") || !strings.Contains(err.Error(), "Claude subscription login") {
		t.Errorf("none: %v", err)
	}

	// a login only: the login
	later := time.Now().Add(time.Hour).UnixMilli()
	_ = os.WriteFile(filepath.Join(home, "auth.json"), []byte(fmt.Sprintf(`{"anthropic":{"type":"oauth","access":"a","refresh":"r","expires":%d}}`, later)), 0o600)
	c, _ = OwnAuth("", env)
	if w := Which(c); w != loginName {
		t.Errorf("login only: %q", w)
	}

	// the key set too: the key first
	vars["ANTHROPIC_API_KEY"] = "k"
	c, _ = OwnAuth("auto", env)
	if w := Which(c); w != "ANTHROPIC_API_KEY" {
		t.Errorf("both: %q", w)
	}

	// an explicit choice wins
	c, _ = OwnAuth("login", env)
	if w := Which(c); w != loginName {
		t.Errorf("login chosen: %q", w)
	}
	c, _ = OwnAuth(" Key ", env)
	if w := Which(c); w != "ANTHROPIC_API_KEY" {
		t.Errorf("key chosen: %q", w)
	}
	delete(vars, "ANTHROPIC_API_KEY")
	if c, _ = OwnAuth("key", env); Has(c) == nil {
		t.Error("key chosen without a key: it fell back to the login")
	}

	if _, err := OwnAuth("password", env); err == nil {
		t.Error("an unknown choice was taken")
	}
}
