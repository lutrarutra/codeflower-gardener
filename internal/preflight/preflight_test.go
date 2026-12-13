package preflight

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func provider(t *testing.T, good string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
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
		Endpoints: map[string]string{"claude": server.URL, "codex": server.URL, "dsh": server.URL},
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
