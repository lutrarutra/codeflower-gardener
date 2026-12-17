package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
)

// repositoryServer answers for o/r: its visibility, and a config whose
// issues the agent works on.
func repositoryServer(t *testing.T, private bool, agent string) *github.Client {
	t.Helper()
	cfg := "version: 1\ndefaults:\n  agent: " + agent + "\nissues:\n  enabled: true\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r":
			json.NewEncoder(w).Encode(map[string]any{"private": private, "default_branch": "main"})
		case "/repos/o/r/contents/.github/codeflower-gardener.yml":
			json.NewEncoder(w).Encode(map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(cfg))})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return github.New(server.URL, "o/r", func(context.Context) (string, error) { return "t", nil })
}

func checkerWith(variables map[string]string) *preflight.Checker {
	return &preflight.Checker{Getenv: func(name string) string { return variables[name] }, AgentEndpoints: map[string]hostconfig.Endpoint{
		// A provider whose key code flower does not keep outside the sandbox.
		"opencode": {Provider: "google"},
	}}
}

func TestDoctorWarnsAboutCredentialsTheAgentCanRead(t *testing.T) {
	for _, c := range []struct {
		name      string
		private   bool
		agent     string
		variables map[string]string
		signIn    bool
		want      string
	}{
		{"public, API key kept outside", false, "claude", map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-x"}, false, ""},
		{"public, setup token", false, "claude", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-x"}, false, "CLAUDE_CODE_OAUTH_TOKEN is in the sandbox"},
		{"public, sign-in", false, "claude", nil, true, "the sign-in is stored in the project with a refresh token"},
		{"public, dsh key kept outside", false, "dsh", map[string]string{"DEEPSEEK_API_KEY": "sk-x"}, false, ""},
		{"public, OpenCode key for another provider", false, "opencode", map[string]string{"OPENCODE_PROVIDER_API_KEY": "x"}, false, "OPENCODE_PROVIDER_API_KEY is in the sandbox"},
		{"private, sign-in", true, "claude", nil, true, ""},
		{"private, setup token", true, "claude", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-x"}, false, ""},
		{"private, sign-in over a key", true, "claude", map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-x"}, true, "takes the place of ANTHROPIC_API_KEY"},
		// Antigravity's sign-in is likely against Google's terms in a gardener, even on a private repository.
		{"private, Antigravity key", true, "antigravity", map[string]string{"GEMINI_API_KEY": "x"}, false, ""},
		{"private, Antigravity sign-in", true, "antigravity", nil, true, "likely against Google's terms"},
		{"private, Antigravity sign-in over a key", true, "antigravity", map[string]string{"GEMINI_API_KEY": "x"}, true, "takes the place of GEMINI_API_KEY"},
	} {
		t.Run(c.name, func(t *testing.T) {
			project := t.TempDir()
			if c.signIn {
				file := map[string]string{
					"claude":      filepath.Join(project, "harness", "claude", ".credentials.json"),
					"antigravity": filepath.Join(project, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token"),
				}[c.agent]
				os.MkdirAll(filepath.Dir(file), 0o700)
				os.WriteFile(file, []byte("{}"), 0o600)
			}
			warnings := credentialWarnings(context.Background(), repositoryServer(t, c.private, c.agent), checkerWith(c.variables), project)
			got := strings.Join(warnings, "\n")
			if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
				t.Fatalf("warnings %q, want %q", got, c.want)
			}
		})
	}
}

func TestACodexSignInIsItsTokens(t *testing.T) {
	project := t.TempDir()
	home := filepath.Join(project, "harness", "codex")
	os.MkdirAll(home, 0o700)
	file := filepath.Join(home, "auth.json")
	os.WriteFile(file, []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-cfproxy-x"}`), 0o600)
	if got := projectSignIn(project, "codex"); got != "" {
		t.Fatalf("a stored key is no sign-in: %q", got)
	}
	os.WriteFile(file, []byte(`{"tokens":{"access_token":"a"}}`), 0o600)
	if got := projectSignIn(project, "codex"); got != file {
		t.Fatalf("got %q", got)
	}
}

func TestACopilotSignInIsReadThroughItsComments(t *testing.T) {
	project := t.TempDir()
	home := filepath.Join(project, "harness", "copilot")
	os.MkdirAll(home, 0o700)
	file := filepath.Join(home, "config.json")
	// As `copilot login` writes it: comment lines, then JSON.
	head := "// User settings belong in settings.json.\n// This file is managed automatically.\n"
	os.WriteFile(file, []byte(head+`{"firstLaunchAt":"2026-03-11T00:00:00.000Z"}`), 0o600)
	if got := projectSignIn(project, "copilot"); got != "" {
		t.Fatalf("no account is no sign-in: %q", got)
	}
	os.WriteFile(file, []byte(head+`{"loggedInUsers":[{"host":"https://github.com","login":"someone"}]}`), 0o600)
	if got := projectSignIn(project, "copilot"); got != file {
		t.Fatalf("got %q", got)
	}
}
