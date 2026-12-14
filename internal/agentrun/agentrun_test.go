package agentrun

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
)

func TestStartAndContinueArgs(t *testing.T) {
	s := config.Settings{Agent: "codex", Model: "gpt-6", Effort: "high", MaxRounds: 4, Timeout: config.Duration(90 * time.Minute), Options: map[string]string{"z": "1", "a": "2"}}
	folders := chats.Folders{Root: "/s/chats/issue-4", Name: "repo"}
	text := strings.Join(StartArgs(s, "podman", "/p/gardener-o-repo", folders), " ")
	for _, want := range []string{
		"task --engine podman --state /p/gardener-o-repo --agent codex --code /s/chats/issue-4/code/repo",
		"--input /s/chats/issue-4/context --output /s/chats/issue-4/gardener --skip-report --jobs off --output-mode raw",
		"--max-rounds 4 --timeout 1h30m0s --model gpt-6 --effort high --option a=2 --option z=1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("start args lack %q: %s", want, text)
		}
	}
	continued := ContinueArgs(s, "docker", "/p/gardener-o-repo/tasks/abc")
	text = strings.Join(continued, " ")
	if !strings.HasPrefix(text, "task --continue /p/gardener-o-repo/tasks/abc --engine docker") || !strings.Contains(text, "--model gpt-6 --effort high") {
		t.Errorf("continue args: %s", text)
	}
	// A continued task keeps its project, agent, folders, network and
	// report; codeflower refuses those flags.
	for _, kept := range []string{"--agent", "--state", "--code", "--input", "--output", "--skip-report", "--isolate-network", "--allowlist"} {
		if slices.Contains(continued, kept) {
			t.Errorf("continue args pass %s: %s", kept, text)
		}
	}
}

func TestFindTaskFolder(t *testing.T) {
	project := t.TempDir()
	write := func(id, output string) {
		directory := filepath.Join(project, "tasks", id)
		os.MkdirAll(directory, 0o755)
		os.WriteFile(filepath.Join(directory, "task.json"), []byte(`{"mounts":[{"source":"/x/code"},{"source":"`+output+`"}]}`), 0o644)
	}
	write("one", "/s/chats/a/gardener")
	write("two", "/s/chats/b/gardener")
	if got := findTaskFolder(project, "/s/chats/b/gardener", time.Time{}); got != filepath.Join(project, "tasks", "two") {
		t.Fatalf("found %q", got)
	}
	if got := findTaskFolder(project, "/s/chats/c/gardener", time.Time{}); got != "" {
		t.Fatalf("found %q for a chat without a task", got)
	}
}

func TestLatestResult(t *testing.T) {
	folder := t.TempDir()
	for _, attempt := range []string{"1", "2", "10"} {
		os.MkdirAll(filepath.Join(folder, "attempts", attempt), 0o755)
		os.WriteFile(filepath.Join(folder, "attempts", attempt, "result.json"), []byte("{}"), 0o644)
	}
	if got := latestResult(folder); got != filepath.Join(folder, "attempts", "10", "result.json") {
		t.Fatalf("latest %q", got)
	}
}

func TestReadRegularRefusesLinks(t *testing.T) {
	directory := t.TempDir()
	secret := filepath.Join(directory, "secret")
	os.WriteFile(secret, []byte("key"), 0o600)
	link := filepath.Join(directory, "summary.md")
	os.Symlink(secret, link)
	if _, err := readRegular(link); err == nil {
		t.Fatal("a link in the output folder was read")
	}
}

func TestAllowlist(t *testing.T) {
	text := Allowlist([]string{"registry.example.org", "@npm"})
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for _, want := range []string{"@conda", "@pypi", "@npm", "@github", "proxy.golang.org", "static.rust-lang.org", "registry.example.org"} {
		if !slices.Contains(lines, want) {
			t.Errorf("allowlist lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "@npm\n") != 1 {
		t.Errorf("duplicates:\n%s", text)
	}
}

func TestAppConfigFileGivesTheKeyVariableAndWhatItIsFor(t *testing.T) {
	data, err := appConfigFile("dsh", appAgent{APIKeyEnv: "DSH_ENDPOINT_API_KEY", BaseURL: "http://llm.cluster:8000/v1", Models: []string{"qwen3-coder"}})
	if err != nil {
		t.Fatal(err)
	}
	want := "# Written by codeflower-gardener for its runs.\nagents:\n    dsh:\n        api_key_env: DSH_ENDPOINT_API_KEY\n        base_url: http://llm.cluster:8000/v1\n        models:\n            - qwen3-coder\n"
	if string(data) != want {
		t.Fatalf("got\n%s", data)
	}
	if data, _ := appConfigFile("claude", appAgent{}); string(data) != "# Written by codeflower-gardener for its runs.\n" {
		t.Fatalf("got\n%s", data)
	}
}
