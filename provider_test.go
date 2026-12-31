package oar

import (
	"reflect"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	env := func(k string) string { return map[string]string{"OPENAI_API_KEY": "sk-o", "AZ": "az-k"}[k] }
	providers := map[string]Provider{
		"ollama": {URL: "http://localhost:11434/v1"},
		"az":     {URL: "https://r.example/v1", KeyEnv: "AZ", Header: map[string]string{"api-key": "$AZ"}},
		"nourl":  {},
		"nokey":  {URL: "http://x/v1", KeyEnv: "MISSING"},
		"gw":     {Protocol: ProtocolAnthropic, URL: "https://gw.example", KeyEnv: "AZ"},
	}
	aliases := map[string]string{"local:small": "ollama/qwen3:8b", "anthropic:opus": "anthropic/claude-opus-x"}
	for _, c := range []struct {
		ref, provider, model, err string
		client                    bool
	}{
		{ref: "", model: ""},
		{ref: "claude-opus-5-5:high", model: "claude-opus-5-5:high"},
		{ref: "anthropic:opus:high", model: "anthropic:opus:high"},
		{ref: "anthropic/claude-haiku-5-5", model: "anthropic/claude-haiku-5-5"},
		{ref: "anthropic:haiku", model: "anthropic/" + Families["haiku"].ID},
		{ref: "anthropic:opus", model: "anthropic/claude-opus-x"}, // settings override
		{ref: "local:small", provider: "ollama", model: "qwen3:8b", client: true},
		{ref: "openai/gpt-5", provider: "openai", model: "gpt-5", client: true},
		{ref: "az/gpt-5", provider: "az", model: "gpt-5", client: true},
		{ref: "gw/claude-x", provider: "gw", model: "claude-x", client: true},
		{ref: "nope/m", err: `unknown provider "nope"`},
		{ref: "nourl/m", err: `provider "nourl" has no url`},
		{ref: "nokey/m", err: "no key for nokey: set MISSING"},
		{ref: "ollama/", err: "names no model"},
	} {
		cfg, err := Resolve(c.ref, providers, aliases, env)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: %v, want %q", c.ref, err, c.err)
			}
			continue
		}
		if err != nil || cfg.Provider != c.provider || cfg.Model != c.model || (cfg.Client != nil) != c.client || (cfg.Auth == nil) == (c.provider == "") {
			t.Errorf("%q: %+v %v", c.ref, cfg, err)
		}
	}
	o, err := providers["az"].OpenAI("az", env)
	if err != nil || o.Key != "" || !reflect.DeepEqual(o.Header, map[string]string{"api-key": "az-k"}) {
		t.Errorf("azure: %+v %v", o, err)
	}
	o, _ = Providers["openai"].OpenAI("openai", env)
	if o.Key != "sk-o" || o.MaxTokensField != "max_completion_tokens" || o.BaseURL != OpenAIURL {
		t.Errorf("openai: %+v", o)
	}
}
