// Package preflight checks an agent's API key before a run starts, so a
// rejected key stops the run with a clear message instead of failing after
// the sandbox has started. An agent without a key uses the sign-in stored in
// the repository's code flower project, which only the run itself can test.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
)

// Credential is a secret an agent can sign in with.
type Credential struct {
	// Variable is the environment variable (its name in secrets.env).
	Variable string
	// Kind is api_key or oauth_token.
	Kind string
}

// Credentials are each agent's secrets, in the order they are preferred.
var Credentials = map[string][]Credential{
	"claude": {{"ANTHROPIC_API_KEY", "api_key"}, {"CLAUDE_CODE_OAUTH_TOKEN", "oauth_token"}},
	"codex":  {{"OPENAI_API_KEY", "api_key"}, {"CODEX_API_KEY", "api_key"}},
	"dsh":    {{"DEEPSEEK_API_KEY", "api_key"}},
	// A Gemini API key from Google AI Studio.
	"antigravity": {{"GEMINI_API_KEY", "api_key"}},
}

// SignInTerms are the agents whose sign-in in the project a gardener can use
// although their terms likely forbid it there, and why: init, login, the
// checks before a run and doctor say so.
var SignInTerms = map[string]string{
	"antigravity": "using a personal Antigravity sign-in in a gardener is likely against Google's terms, which forbid sharing one person's entitlements with others, as answering other people's issues does; a Gemini API key is not",
}

// EndpointCredentials are the secrets of an agent whose key is for the
// provider or endpoint serve.yml names (agents.<id>): OpenCode's provider,
// or an endpoint of the user's own for dsh or OpenCode.
var EndpointCredentials = map[string]Credential{
	"dsh":      {"DSH_ENDPOINT_API_KEY", "api_key"},
	"opencode": {"OPENCODE_PROVIDER_API_KEY", "api_key"},
}

// ProxiedProviders are OpenCode's providers whose keys code flower keeps
// outside the sandbox (the providers of its key proxy in OpenCode's
// descriptor in codeflower-sandbox), with the URL that lists their models to
// check a key, and the header the key goes in.
var ProxiedProviders = map[string]struct{ ModelList, Header string }{
	"anthropic":  {"https://api.anthropic.com/v1/models?limit=1", "x-api-key"},
	"openai":     {"https://api.openai.com/v1/models", "Authorization"},
	"openrouter": {"https://openrouter.ai/api/v1/key", "Authorization"},
	"deepseek":   {"https://api.deepseek.com/models", "Authorization"},
	"opencode":   {"https://opencode.ai/zen/v1/models", "Authorization"},
}

// Variables are every credential variable, for passing them on.
func Variables() []string {
	var names []string
	for _, agent := range []string{"claude", "codex", "dsh", "opencode", "antigravity"} {
		for _, credential := range Credentials[agent] {
			names = append(names, credential.Variable)
		}
		if credential, ok := EndpointCredentials[agent]; ok {
			names = append(names, credential.Variable)
		}
	}
	return names
}

// Checker tests credentials against the providers.
type Checker struct {
	HTTP *http.Client
	// Endpoints replace the providers' model-list URLs (tests).
	Endpoints map[string]string
	// Getenv reads the environment.
	Getenv func(string) string
	// AgentEndpoints are serve.yml's agents: what each agent's key is for,
	// where it is not the agent's one provider.
	AgentEndpoints map[string]hostconfig.Endpoint
}

// endpoint is serve.yml's endpoint for the agent, if it has one.
func (c *Checker) endpoint(agent string) (hostconfig.Endpoint, bool) {
	endpoint, ok := c.AgentEndpoints[agent]
	return endpoint, ok && (endpoint.BaseURL != "" || endpoint.Provider != "")
}

// Credentials are the agent's secrets, in the order they are preferred: the
// endpoint's when serve.yml gives it one; none for OpenCode without one,
// as a key alone does not say which of its providers it is for.
func (c *Checker) Credentials(agent string) []Credential {
	if _, ok := c.endpoint(agent); ok {
		return []Credential{EndpointCredentials[agent]}
	}
	return Credentials[agent]
}

// KeptOutsideSandbox is whether code flower keeps the agent's API key out of
// the sandbox, adding it to the agent's requests itself (its key proxy: the
// agents whose descriptors in codeflower-sandbox have a keyProxy). A
// subscription token, a sign-in, and a key for one of OpenCode's providers
// the proxy does not know are in the sandbox, where the agent can read them.
func (c *Checker) KeptOutsideSandbox(agent string) bool {
	switch agent {
	case "claude", "codex", "dsh", "antigravity":
		return true
	case "opencode":
		endpoint, _ := c.endpoint(agent)
		_, proxied := ProxiedProviders[endpoint.Provider]
		return endpoint.BaseURL != "" || proxied
	}
	return false
}

// Readable says, for a credential, whether the agent in the sandbox can read
// it, and so a prompt injection that takes the agent over.
func (c *Checker) Readable(agent string, credential Credential) bool {
	return credential.Kind == "oauth_token" || !c.KeptOutsideSandbox(agent)
}

var endpoints = map[string]string{
	"claude": "https://api.anthropic.com/v1/models?limit=1",
	"codex":  "https://api.openai.com/v1/models",
	"dsh":    "https://api.deepseek.com/models",
	// Google's key header (x-goog-api-key), as Antigravity sends it.
	"antigravity": "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1",
}

// Result is the outcome for one agent.
type Result struct {
	Agent string
	// Variable is the credential that will be used, when one is set.
	Variable string
	// OK is false when the run cannot start.
	OK bool
	// Message says what was found: the problem, or how far the credential
	// was verified.
	Message string
}

// Choose returns the credential an agent will use: the first one set.
func (c *Checker) Choose(agent string) (Credential, string, bool) {
	for _, credential := range c.Credentials(agent) {
		if value := strings.TrimSpace(c.Getenv(credential.Variable)); value != "" {
			return credential, value, true
		}
	}
	return Credential{}, "", false
}

// Check tests an agent's credential.
func (c *Checker) Check(ctx context.Context, agent string) Result {
	credential, value, found := c.Choose(agent)
	endpoint, hasEndpoint := c.endpoint(agent)
	switch {
	case !found && SignInTerms[agent] != "":
		return Result{Agent: agent, OK: true, Message: fmt.Sprintf("no %s is set, so it uses the sign-in stored in the repository's project (`codeflower-gardener login`), which the agent can read; %s", Credentials[agent][0].Variable, SignInTerms[agent])}
	case !found && hasEndpoint && endpoint.BaseURL != "":
		return Result{Agent: agent, OK: true, Message: fmt.Sprintf("no %s is set, so it calls %s without a key", EndpointCredentials[agent].Variable, endpoint.BaseURL)}
	case !found:
		return Result{Agent: agent, OK: true, Message: "no API key is set, so it uses the sign-in stored in the repository's project (`codeflower-gardener login`), which the agent can read"}
	}
	result := Result{Agent: agent, Variable: credential.Variable, OK: true}
	if credential.Kind == "oauth_token" && !strings.HasPrefix(value, "sk-ant-oat") {
		result.OK = false
		result.Message = fmt.Sprintf("%s does not look like a token from `claude setup-token` (it should start with sk-ant-oat)", credential.Variable)
		return result
	}
	status, err := c.probe(ctx, agent, credential, value)
	switch {
	case errors.Is(err, errNotChecked):
		result.Message = fmt.Sprintf("%s is set; keys for %s are not checked before a run", credential.Variable, endpoint.Provider)
	case err != nil:
		result.Message = fmt.Sprintf("%s is set; it could not be verified (%v)", credential.Variable, err)
	case status == http.StatusOK:
		result.Message = fmt.Sprintf("%s works", credential.Variable)
	case credential.Kind == "oauth_token":
		// The model list may not take subscription tokens; the run will tell.
		result.Message = fmt.Sprintf("%s is set; the provider did not confirm it (%d), so the run will tell", credential.Variable, status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		result.OK = false
		result.Message = fmt.Sprintf("%s was rejected by the provider (%d): it is wrong, revoked or expired", credential.Variable, status)
	default:
		result.Message = fmt.Sprintf("%s is set; the provider answered %d, so it could not be verified", credential.Variable, status)
	}
	return result
}

var errNotChecked = errors.New("not checked")

func (c *Checker) probe(ctx context.Context, agent string, credential Credential, value string) (int, error) {
	url := endpoints[agent]
	header := ""
	if endpoint, ok := c.endpoint(agent); ok {
		// The endpoint's own model list, or that of OpenCode's provider.
		provider, known := ProxiedProviders[endpoint.Provider]
		switch {
		case endpoint.BaseURL != "":
			url, header = strings.TrimRight(endpoint.BaseURL, "/")+"/models", "Authorization"
		case known:
			url, header = provider.ModelList, provider.Header
		default:
			return 0, errNotChecked
		}
	}
	if c.Endpoints != nil && c.Endpoints[agent] != "" {
		url = c.Endpoints[agent]
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	switch {
	case header == "x-api-key":
		request.Header.Set("x-api-key", value)
		request.Header.Set("anthropic-version", "2023-06-01")
	case header != "":
		request.Header.Set("Authorization", "Bearer "+value)
	case agent == "antigravity":
		request.Header.Set("x-goog-api-key", value)
	case agent == "claude" && credential.Kind == "api_key":
		request.Header.Set("x-api-key", value)
		request.Header.Set("anthropic-version", "2023-06-01")
	case agent == "claude":
		request.Header.Set("Authorization", "Bearer "+value)
		request.Header.Set("anthropic-version", "2023-06-01")
		request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	default:
		request.Header.Set("Authorization", "Bearer "+value)
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	response.Body.Close()
	return response.StatusCode, nil
}
