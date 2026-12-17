package preflight

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
)

func provider(t *testing.T, good string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		if key == "" {
			key = r.Header.Get("x-goog-api-key")
		}
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		switch key {
		case good:
			w.WriteHeader(http.StatusOK)
		case "flaky":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func checker(server *httptest.Server, env map[string]string) *Checker {
	return &Checker{
		Getenv:    func(name string) string { return env[name] },
		Endpoints: map[string]string{"claude": server.URL, "codex": server.URL, "dsh": server.URL, "antigravity": server.URL},
	}
}

func TestCheck(t *testing.T) {
	server := provider(t, "good")
	ctx := context.Background()
	cases := []struct {
		agent string
		env   map[string]string
		ok    bool
		want  string
	}{
		{"claude", nil, true, "sign-in stored in the repository's project"},
		{"claude", map[string]string{"ANTHROPIC_API_KEY": "good"}, true, "ANTHROPIC_API_KEY works"},
		{"claude", map[string]string{"ANTHROPIC_API_KEY": "bad"}, false, "rejected by the provider (401)"},
		{"claude", map[string]string{"ANTHROPIC_API_KEY": "flaky"}, true, "could not be verified"},
		{"claude", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-x"}, true, "the run will tell"},
		{"claude", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-api03-x"}, false, "claude setup-token"},
		{"codex", map[string]string{"CODEX_API_KEY": "good"}, true, "CODEX_API_KEY works"},
		{"codex", map[string]string{"OPENAI_API_KEY": "good", "CODEX_API_KEY": "bad"}, true, "OPENAI_API_KEY works"},
		{"dsh", map[string]string{"DEEPSEEK_API_KEY": "bad"}, false, "rejected"},
		{"opencode", map[string]string{"OPENAI_API_KEY": "good"}, true, "sign-in stored in the repository's project"},
		// Antigravity's sign-in works, with a note on Google's terms; its key goes in Google's header.
		{"antigravity", nil, true, "likely against Google's terms"},
		{"antigravity", map[string]string{"GEMINI_API_KEY": "good"}, true, "GEMINI_API_KEY works"},
		{"antigravity", map[string]string{"GEMINI_API_KEY": "bad"}, false, "rejected"},
	}
	for _, c := range cases {
		result := checker(server, c.env).Check(ctx, c.agent)
		if result.OK != c.ok || !strings.Contains(result.Message, c.want) {
			t.Errorf("%s %v: %+v, want ok=%v and %q", c.agent, c.env, result, c.ok, c.want)
		}
	}
}

func TestUnreachableProviderIsOnlyAWarning(t *testing.T) {
	c := &Checker{Getenv: func(string) string { return "key" }, Endpoints: map[string]string{"dsh": "http://127.0.0.1:1"}}
	result := c.Check(context.Background(), "dsh")
	if !result.OK || !strings.Contains(result.Message, "could not be verified") {
		t.Fatalf("%+v", result)
	}
}

func TestCheckFollowsServeYmlsEndpoints(t *testing.T) {
	server := provider(t, "good")
	ctx := context.Background()
	endpoints := map[string]hostconfig.Endpoint{
		"dsh":      {BaseURL: server.URL + "/v1"},
		"opencode": {Provider: "google"},
	}
	env := map[string]string{"DEEPSEEK_API_KEY": "good", "DSH_ENDPOINT_API_KEY": "bad", "OPENCODE_PROVIDER_API_KEY": "x"}
	c := &Checker{Getenv: func(name string) string { return env[name] }, AgentEndpoints: endpoints}
	// The endpoint's key, checked at its own model list; not DeepSeek's.
	if result := c.Check(ctx, "dsh"); result.OK || result.Variable != "DSH_ENDPOINT_API_KEY" {
		t.Fatalf("dsh: %+v", result)
	}
	env["DSH_ENDPOINT_API_KEY"] = "good"
	if result := c.Check(ctx, "dsh"); !result.OK || !strings.Contains(result.Message, "works") {
		t.Fatalf("dsh: %+v", result)
	}
	// A provider the gardener cannot check, whose key the agent can read.
	if result := c.Check(ctx, "opencode"); !result.OK || !strings.Contains(result.Message, "not checked") {
		t.Fatalf("opencode: %+v", result)
	}
	if c.KeptOutsideSandbox("opencode") || !c.KeptOutsideSandbox("dsh") {
		t.Fatal("kept outside")
	}
	endpoints["opencode"] = hostconfig.Endpoint{Provider: "openrouter"}
	if !c.KeptOutsideSandbox("opencode") {
		t.Fatal("openrouter's key is kept outside")
	}
	// OpenCode without a provider: a key alone is not used.
	delete(endpoints, "opencode")
	if result := c.Check(ctx, "opencode"); result.Variable != "" || !strings.Contains(result.Message, "sign-in") {
		t.Fatalf("opencode: %+v", result)
	}
	// An endpoint without a key.
	delete(env, "DSH_ENDPOINT_API_KEY")
	if result := c.Check(ctx, "dsh"); !result.OK || !strings.Contains(result.Message, "without a key") {
		t.Fatalf("dsh: %+v", result)
	}
}

func TestAntigravitysKeyIsKeptOutsideAndPassedOn(t *testing.T) {
	if !(&Checker{}).KeptOutsideSandbox("antigravity") {
		t.Fatal("Antigravity's key is kept outside the sandbox")
	}
	found := false
	for _, name := range Variables() {
		found = found || name == "GEMINI_API_KEY"
	}
	if !found {
		t.Fatalf("GEMINI_API_KEY is not among the credential variables: %v", Variables())
	}
}

func TestCopilotsTokenIsReadableAndItsProviderKeyIsNot(t *testing.T) {
	server := provider(t, "github_pat_good")
	ctx := context.Background()
	env := map[string]string{}
	endpoints := map[string]hostconfig.Endpoint{}
	c := &Checker{Getenv: func(name string) string { return env[name] }, AgentEndpoints: endpoints,
		Endpoints: map[string]string{"copilot": server.URL}}
	// No token: the project's sign-in, with the terms.
	if result := c.Check(ctx, "copilot"); !result.OK || !strings.Contains(result.Message, "machine account") {
		t.Fatalf("sign-in: %+v", result)
	}
	env["COPILOT_GITHUB_TOKEN"] = "ghp_classic"
	if result := c.Check(ctx, "copilot"); result.OK || !strings.Contains(result.Message, "fine-grained") {
		t.Fatalf("classic: %+v", result)
	}
	env["COPILOT_GITHUB_TOKEN"] = "github_pat_good"
	result := c.Check(ctx, "copilot")
	if !result.OK || !strings.Contains(result.Message, "working GitHub token") || !strings.Contains(result.Message, "machine account") {
		t.Fatalf("token: %+v", result)
	}
	credential, _, _ := c.Choose("copilot")
	if c.KeptOutsideSandbox("copilot") || !c.Readable("copilot", credential) {
		t.Fatal("the token is in the sandbox")
	}
	env["COPILOT_GITHUB_TOKEN"] = "github_pat_revoked"
	if result := c.Check(ctx, "copilot"); result.OK {
		t.Fatalf("revoked: %+v", result)
	}
	// A provider's key: kept outside, and no terms note.
	endpoints["copilot"] = hostconfig.Endpoint{Provider: "openrouter"}
	env["COPILOT_ENDPOINT_API_KEY"] = "github_pat_good"
	result = c.Check(ctx, "copilot")
	credential, _, _ = c.Choose("copilot")
	if result.Variable != "COPILOT_ENDPOINT_API_KEY" || strings.Contains(result.Message, "machine account") ||
		!c.KeptOutsideSandbox("copilot") || c.Readable("copilot", credential) {
		t.Fatalf("provider: %+v", result)
	}
	if TermsApply("copilot", credential, true, false) || !TermsApply("copilot", credential, true, true) {
		t.Fatal("terms apply to a sign-in, not to a provider's key")
	}
}

// Pi: a key only for the provider serve.yml names, kept outside the sandbox;
// without one, the project's sign-in, with the terms of an account.
func TestPisKeyIsForServeYmlsProvider(t *testing.T) {
	server := provider(t, "good")
	ctx := context.Background()
	env := map[string]string{}
	endpoints := map[string]hostconfig.Endpoint{}
	c := &Checker{Getenv: func(name string) string { return env[name] }, AgentEndpoints: endpoints,
		Endpoints: map[string]string{"pi": server.URL}}
	if result := c.Check(ctx, "pi"); !result.OK || !strings.Contains(result.Message, "/login") {
		t.Fatalf("sign-in: %+v", result)
	}
	if !TermsApply("pi", Credential{}, false, true) {
		t.Fatal("terms apply to a sign-in")
	}
	endpoints["pi"] = hostconfig.Endpoint{Provider: "google"}
	env["PI_PROVIDER_API_KEY"] = "good"
	result := c.Check(ctx, "pi")
	credential, _, _ := c.Choose("pi")
	if !result.OK || result.Variable != "PI_PROVIDER_API_KEY" || !strings.HasSuffix(result.Message, "works") ||
		!c.KeptOutsideSandbox("pi") || c.Readable("pi", credential) || TermsApply("pi", credential, true, false) {
		t.Fatalf("provider: %+v", result)
	}
	env["PI_PROVIDER_API_KEY"] = "bad"
	if result := c.Check(ctx, "pi"); result.OK {
		t.Fatalf("rejected: %+v", result)
	}
	found := false
	for _, name := range Variables() {
		found = found || name == "PI_PROVIDER_API_KEY"
	}
	if !found {
		t.Fatalf("PI_PROVIDER_API_KEY is not among the credential variables: %v", Variables())
	}
}
