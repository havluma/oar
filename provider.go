package oar

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// The protocols a provider speaks: two cover most model services.
const (
	ProtocolAnthropic = "anthropic" // Anthropic's Messages API
	ProtocolOpenAI    = "openai"    // any OpenAI-compatible /chat/completions endpoint
)

// Provider is a model service, by the protocol it speaks rather than by
// vendor: a new service is a settings entry, not code.
type Provider struct {
	// Protocol is ProtocolAnthropic or ProtocolOpenAI (empty: openai, or a
	// built-in provider's own).
	Protocol string `json:"protocol,omitempty"`
	// URL is where it answers (openai: up to before /chat/completions);
	// empty for the built-in anthropic: ANTHROPIC_BASE_URL, else Anthropic.
	URL string `json:"url,omitempty"`
	// KeyEnv is the variable of its key (empty: none, a local server).
	KeyEnv string `json:"key_env,omitempty"`
	// Header are more headers of every request (openai); a value "$NAME"
	// is the variable NAME, and when that is KeyEnv the key goes in this
	// header instead of as a bearer token (Azure: {"api-key": "$AZURE_OPENAI_API_KEY"}).
	Header map[string]string `json:"header,omitempty"`
	// MaxTokensField names the answer length limit (openai; empty: max_tokens).
	MaxTokensField string `json:"max_tokens_field,omitempty"`
	// Tools is how an openai model calls tools: "" or "native" (the plain
	// JSON protocol once it turns out to have none), or "json" from the start.
	Tools string `json:"tools,omitempty"`
}

// Providers are the built-in providers; settings may add or override.
var Providers = map[string]Provider{
	"anthropic": {Protocol: ProtocolAnthropic, KeyEnv: "ANTHROPIC_API_KEY"},
	"openai":    {Protocol: ProtocolOpenAI, URL: OpenAIURL, KeyEnv: "OPENAI_API_KEY", MaxTokensField: "max_completion_tokens"},
}

// Ref reads a model reference: an alias (aliases over ModelAliases), or
// "provider/model" (providers over Providers), or a bare Anthropic model
// ("claude-opus-5-5:high", "anthropic:opus:high"). model is as the
// built-in anthropic takes it (the reference as written, ModelID reads
// it), else the part after the provider.
func Ref(ref string, providers map[string]Provider, aliases map[string]string) (name string, p Provider, model string, err error) {
	ref = strings.TrimSpace(ref)
	if to, ok := aliases[ref]; ok {
		ref = strings.TrimSpace(to)
	} else if to, ok := ModelAliases[ref]; ok {
		ref = to
	}
	name, model, ok := strings.Cut(ref, "/")
	if !ok {
		name, model = "anthropic", ref
	}
	p, own := providers[name]
	builtin, known := Providers[name]
	if !own && !known {
		return name, p, model, fmt.Errorf("unknown provider %q in %q (known: %s)", name, ref, strings.Join(providerNames(providers), ", "))
	}
	if !own {
		p = builtin
	} else if p.Protocol == "" {
		p.Protocol = cmp.Or(builtin.Protocol, ProtocolOpenAI)
	}
	switch p.Protocol {
	case ProtocolAnthropic, ProtocolOpenAI:
	default:
		return name, p, model, fmt.Errorf("provider %q: protocol %q is neither %s nor %s", name, p.Protocol, ProtocolAnthropic, ProtocolOpenAI)
	}
	if p.Protocol == ProtocolOpenAI && strings.TrimSpace(p.URL) == "" {
		return name, p, model, fmt.Errorf("provider %q has no url", name)
	}
	if strings.TrimSpace(model) == "" && !(name == "anthropic" && !ok) {
		return name, p, model, fmt.Errorf("%q names no model of %s", ref, name)
	}
	if name == "anthropic" && p.URL == "" {
		model = ref
	}
	return name, p, model, nil
}

func providerNames(own map[string]Provider) []string {
	all := maps.Clone(Providers)
	maps.Copy(all, own)
	return slices.Sorted(maps.Keys(all))
}

// Resolve is the model a reference names (Ref) as Config's Client,
// Provider and Model (and Auth): the built-in anthropic leaves Client nil
// and takes Auth from OwnAuth (the API key when it is set, else the Claude
// login; a caller may set its own), any other provider gets its Client.
// env reads the keys (nil: os.Getenv).
func Resolve(ref string, providers map[string]Provider, aliases map[string]string, env func(string) string) (Config, error) {
	if env == nil {
		env = os.Getenv
	}
	name, p, model, err := Ref(ref, providers, aliases)
	if err != nil {
		return Config{}, err
	}
	if p.Protocol == ProtocolAnthropic && p.URL == "" && (p.KeyEnv == "" || p.KeyEnv == "ANTHROPIC_API_KEY") {
		auth, err := OwnAuth(AuthAuto, env)
		return Config{Model: model, Auth: auth}, err
	}
	c, err := p.Client(name, env)
	if err != nil {
		return Config{}, err
	}
	return Config{Client: c, Provider: name, Model: model}, nil
}

// Client is the model of p (named name in errors), its key read with env.
func (p Provider) Client(name string, env func(string) string) (Model, error) {
	if env == nil {
		env = os.Getenv
	}
	if p.Protocol == ProtocolAnthropic {
		variable := cmp.Or(p.KeyEnv, "ANTHROPIC_API_KEY")
		if _, err := needKey(name, variable, env); err != nil {
			return nil, err
		}
		return &Anthropic{Auth: EnvKey(variable, env), BaseURL: p.URL, Retries: 3}, nil
	}
	o, err := p.OpenAI(name, env)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(p.Tools, "json") {
		return PlainTools{Model: o}, nil
	}
	return WithToolFallback(o), nil
}

// OpenAI is the endpoint of an openai provider p (named name in errors).
func (p Provider) OpenAI(name string, env func(string) string) (*OpenAI, error) {
	if env == nil {
		env = os.Getenv
	}
	if strings.TrimSpace(p.URL) == "" {
		return nil, fmt.Errorf("provider %q has no url", name)
	}
	o := &OpenAI{BaseURL: strings.TrimRight(p.URL, "/"), Retries: 3, MaxTokensField: p.MaxTokensField}
	if p.KeyEnv != "" {
		var err error
		if o.Key, err = needKey(name, p.KeyEnv, env); err != nil {
			return nil, err
		}
	}
	for k, v := range p.Header {
		if variable, ok := strings.CutPrefix(v, "$"); ok {
			v = env(variable)
			if variable == p.KeyEnv {
				o.Key = "" // in this header instead
			}
		}
		if o.Header == nil {
			o.Header = map[string]string{}
		}
		o.Header[k] = v
	}
	return o, nil
}

// needKey is the variable's value, or an error that says to set it.
func needKey(name, variable string, env func(string) string) (string, error) {
	if k := env(variable); k != "" {
		return k, nil
	}
	return "", fmt.Errorf("no key for %s: set %s", name, variable)
}
