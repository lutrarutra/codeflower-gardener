package config

import (
	"strings"
	"testing"
	"time"
)

const full = `
version: 1
defaults:
  agent: claude
  model: opus
  effort: high
  timeout: 45m
  isolate_network: true
  network: [registry.example.org, "*.example.com"]
access:
  permission: write
  users: [alice]
limits:
  runs_per_day: 5
trigger: "@my-gardener"
tasks:
  deps:
    schedule: weekly
    prompt: .github/gardener/deps.md
    check: ./check.sh
    title: "update to {{target}}"
  audit:
    schedule: "0 3 1 * *"
    prompt: audit.md
    output: issue
    agent: codex
    model: gpt-6
    options: {fast: "on"}
issues:
  enabled: true
  label: bot
  effort: max
  max_rounds: 5
  access: {permission: maintain}
replies:
  effort: low
  timeout: 20m
`

func TestParseFull(t *testing.T) {
	c, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.TaskNames(); strings.Join(got, ",") != "audit,deps" {
		t.Fatalf("task names %v", got)
	}
	deps := c.TaskSettings("deps")
	if deps.Agent != "claude" || deps.Model != "opus" || deps.MaxRounds != 3 || deps.Timeout != Duration(45*time.Minute) {
		t.Fatalf("deps settings %+v", deps)
	}
	audit := c.TaskSettings("audit")
	if audit.Agent != "codex" || audit.Model != "gpt-6" || audit.Effort != "high" || audit.Options["fast"] != "on" {
		t.Fatalf("audit settings %+v", audit)
	}
	if c.Tasks["audit"].TaskOutput() != "issue" || c.Tasks["deps"].TaskOutput() != "pull-request" {
		t.Fatal("outputs")
	}
	issues := c.IssueSettings()
	if issues.Effort != "max" || issues.MaxRounds != 5 || issues.Model != "opus" {
		t.Fatalf("issue settings %+v", issues)
	}
	if !c.IssuesEnabled() || c.IssueLabel() != "bot" || c.TriggerPhrase() != "@my-gardener" || !c.RepliesEnabled() {
		t.Fatal("issue and reply switches")
	}
	if a := c.IssueAccess(); a.Permission != "maintain" || len(a.Users) != 1 {
		t.Fatalf("issue access %+v (users inherit, permission overrides)", a)
	}
	if a := c.ReplyAccess(); a.Permission != "write" || a.Users[0] != "alice" {
		t.Fatalf("reply access %+v", a)
	}
}

func TestReplySettingsPinAgentAndModel(t *testing.T) {
	c, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	fromPR := Resolve(Settings{Agent: "codex", Model: "gpt-6", Effort: "high"}, c.Tasks["audit"].Settings)
	reply := c.ReplySettings(fromPR)
	if reply.Agent != "codex" || reply.Model != "gpt-6" {
		t.Fatalf("agent and model must come from the PR: %+v", reply)
	}
	if reply.Effort != "low" || reply.Timeout != Duration(20*time.Minute) {
		t.Fatalf("replies' own effort and timeout win: %+v", reply)
	}
	if reply.Options["fast"] != "on" {
		t.Fatalf("the task's options carry over: %+v", reply)
	}
}

func TestDefaultsWithMinimalConfig(t *testing.T) {
	c, err := Parse([]byte("version: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.IssuesEnabled() {
		t.Fatal("issue runs must be off without an issues section")
	}
	if !c.RepliesEnabled() {
		t.Fatal("replies are on by default")
	}
	if c.TriggerPhrase() != DefaultTrigger || c.IssueLabel() != DefaultLabel {
		t.Fatal("trigger and label defaults")
	}
	if a := c.IssueAccess(); a.Permission != "write" {
		t.Fatalf("default permission %q", a.Permission)
	}
	if s := c.IssueSettings(); s.Agent != "claude" || s.MaxRounds != 3 || s.Timeout != Duration(time.Hour) {
		t.Fatalf("built-in settings %+v", s)
	}
}

func TestRepliesCanBeTurnedOff(t *testing.T) {
	c, err := Parse([]byte("version: 1\nreplies:\n  enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.RepliesEnabled() {
		t.Fatal("replies.enabled: false")
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"":                      "empty",
		"version: 2\n":          "version: must be 1",
		"version: 1\ntypo: 1\n": "field typo not found",
		"version: 1\ndefaults:\n  agent: gemini\n":                                                                "defaults.agent",
		"version: 1\ndefaults:\n  timeout: soon\n":                                                                "not a duration",
		"version: 1\naccess:\n  permission: read\n":                                                               "access.permission",
		"version: 1\ntrigger: gardener\n":                                                                         "trigger: must start",
		"version: 1\ntasks:\n  Bad_Name:\n    schedule: daily\n    prompt: x.md\n":                                "names are lowercase",
		"version: 1\ntasks:\n  doctor:\n    schedule: daily\n    prompt: x.md\n":                                  "not doctor",
		"version: 1\ntasks:\n  a:\n    schedule: hourly\n    prompt: x.md\n":                                      "five fields",
		"version: 1\ntasks:\n  a:\n    schedule: daily\n":                                                         "prompt",
		"version: 1\ntasks:\n  a:\n    schedule: daily\n    prompt: x\n    output: comment\n":                     "output",
		"version: 1\nreplies:\n  agent: codex\n":                                                                  "agent and model come from the pull request",
		"version: 1\ndefaults:\n  network: [\"http://x\"]\n":                                                      "not a host name",
		"version: 1\ndefaults:\n  network: [open]\n":                                                              "open is not needed",
		"version: 1\ndefaults:\n  network: [x.org]\n":                                                             "isolate_network is not true",
		"version: 1\ndefaults:\n  isolate_network: true\nissues:\n  isolate_network: false\n  network: [x.org]\n": "issues.network",
	}
	for text, want := range cases {
		_, err := Parse([]byte(text))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want an error with %q", text, err, want)
		}
	}
}

func TestNetworkIsOpenUnlessIsolated(t *testing.T) {
	c, err := Parse([]byte("version: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.IssueSettings().Isolated() {
		t.Fatal("isolated without isolate_network")
	}
	c, err = Parse([]byte("version: 1\ndefaults:\n  isolate_network: true\n  network: [x.org]\ntasks:\n  open:\n    schedule: daily\n    prompt: p.md\n    isolate_network: false\n    network: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s := c.IssueSettings(); !s.Isolated() || len(s.Network) != 1 {
		t.Fatalf("issues %+v", s)
	}
	if c.TaskSettings("open").Isolated() {
		t.Fatal("a task turns isolation off again")
	}
}
