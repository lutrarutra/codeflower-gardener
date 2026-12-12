// Package preflight checks an agent's credential before a run starts, so a
// missing or rejected key stops the run with a clear message instead of
// failing after the sandbox has started.
package preflight

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Credential is a secret an agent can sign in with.
type Credential struct {
	// Variable is the environment variable (the repository secret's name).
	Variable string
	// Kind is api_key or oauth_token.
	Kind string
}

// Credentials are each agent's secrets, in the order they are preferred.
var Credentials = map[string][]Credential{
	"claude": {{"ANTHROPIC_API_KEY", "api_key"}, {"CLAUDE_CODE_OAUTH_TOKEN", "oauth_token"}},
	"codex":  {{"OPENAI_API_KEY", "api_key"}, {"CODEX_API_KEY", "api_key"}},
	"dsh":    {{"DEEPSEEK_API_KEY", "api_key"}},
}

// Variables are every credential variable, for passing them on.
func Variables() []string {
	var names []string
	for _, agent := range []string{"claude", "codex", "dsh"} {
		for _, credential := range Credentials[agent] {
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
}

var endpoints = map[string]string{
	"claude": "https://api.anthropic.com/v1/models?limit=1",
	"codex":  "https://api.openai.com/v1/models",
	"dsh":    "https://api.deepseek.com/models",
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
	for _, credential := range Credentials[agent] {
		if value := strings.TrimSpace(c.Getenv(credential.Variable)); value != "" {
			return credential, value, true
		}
	}
	return Credential{}, "", false
}

// Check tests an agent's credential.
func (c *Checker) Check(ctx context.Context, agent string) Result {
	credentials, known := Credentials[agent]
	if !known {
		return Result{Agent: agent, Message: fmt.Sprintf("the gardener cannot sign in %s yet", agent)}
	}
	credential, value, found := c.Choose(agent)
	if !found {
		names := make([]string, len(credentials))
		for index, credential := range credentials {
			names[index] = credential.Variable
		}
		return Result{Agent: agent, Message: fmt.Sprintf("%s needs one of these repository secrets, and none is set: %s", agent, strings.Join(names, ", "))}
	}
	result := Result{Agent: agent, Variable: credential.Variable, OK: true}
	if credential.Kind == "oauth_token" && !strings.HasPrefix(value, "sk-ant-oat") {
		result.OK = false
		result.Message = fmt.Sprintf("%s does not look like a token from `claude setup-token` (it should start with sk-ant-oat)", credential.Variable)
		return result
	}
	status, err := c.probe(ctx, agent, credential, value)
	switch {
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

func (c *Checker) probe(ctx context.Context, agent string, credential Credential, value string) (int, error) {
	url := endpoints[agent]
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
