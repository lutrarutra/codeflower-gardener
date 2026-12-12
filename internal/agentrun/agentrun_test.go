package agentrun

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
)

func TestTaskArgs(t *testing.T) {
	s := config.Settings{Agent: "codex", Model: "gpt-6", Effort: "high", MaxRounds: 4, Timeout: config.Duration(90 * time.Minute), Options: map[string]string{"z": "1", "a": "2"}}
	args := TaskArgs(s, Options{Repo: "/w/repo", Work: "/t/work"}, "/t/work/input/context", "/t/work/gardener", "/t/work/prompt.md")
	text := strings.Join(args, " ")
	for _, want := range []string{
		"task --engine docker --state /t/work/project --agent codex --code /w/repo",
		"--input /t/work/input/context --output /t/work/gardener --skip-report --jobs off --output-mode raw",
		"--max-rounds 4 --prompt /t/work/prompt.md --timeout 1h30m0s --model gpt-6 --effort high --option a=2 --option z=1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("args lack %q: %s", want, text)
		}
	}
	if slices.Contains(args, "--isolate-network") {
		t.Error("isolation is added by Agent, with the allowlist")
	}
}

func TestAllowlist(t *testing.T) {
	text := Allowlist([]string{"registry.example.org", "@npm", "open"})
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for _, want := range []string{"@conda", "@pypi", "@npm", "@github", "proxy.golang.org", "static.rust-lang.org", "registry.example.org"} {
		if !slices.Contains(lines, want) {
			t.Errorf("allowlist lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "@npm\n") != 1 || slices.Contains(lines, "open") {
		t.Errorf("duplicates or open:\n%s", text)
	}
}
