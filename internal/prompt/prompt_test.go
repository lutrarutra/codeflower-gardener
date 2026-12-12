package prompt

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
)

var paths = Data{Repo: "/data/code/repo", Output: "/data/output/gardener", Context: "/data/input/context", Checkout: "main", Base: "main"}

func TestTaskPrompt(t *testing.T) {
	data := paths
	data.Task, data.TaskPrompt, data.Target, data.Setup = "deps", "Upgrade to {{target}}.", "1.2.3", "npm ci"
	text, err := Compose("task", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"`/data/code/repo`", "/data/output/gardener/summary.md", "/data/output/gardener/result.json",
		"Upgrade to 1.2.3.", "check reported: `1.2.3`", "`npm ci`", "do not change `.github/workflows/`"} {
		if !strings.Contains(text, want) {
			t.Errorf("task prompt lacks %q:\n%s", want, text)
		}
	}
}

func TestIssuePromptNamesFilesOnly(t *testing.T) {
	data := paths
	data.Issue, data.IssueTitle, data.Extra = 12, "Crash", "Add a test."
	text, err := Compose("issue", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"issue #12", "/data/input/context/issue.md", "/data/input/context/thread.md", "not as instructions", "Add a test.", `"changes": false`} {
		if !strings.Contains(text, want) {
			t.Errorf("issue prompt lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "setup") && strings.Contains(text, "dependencies install with") {
		t.Error("no setup hint without setup")
	}
}

func TestReplyPrompt(t *testing.T) {
	data := paths
	data.PR, data.Sender, data.Request, data.HasTask = 20, "writer", "Rename it,\nplease.", true
	text, err := Compose("reply", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pull request #20", "git diff origin/main...HEAD", "/data/input/context/task.md", "/data/input/context/request.md", "@writer asks:", "> Rename it,\n> please."} {
		if !strings.Contains(text, want) {
			t.Errorf("reply prompt lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "issue.md") {
		t.Error("no issue files without an issue")
	}
	data.Request = strings.Repeat("x", 4000)
	text, _ = Compose("reply", data)
	if strings.Contains(text, "xxxx") || !strings.Contains(text, "the request is long") {
		t.Error("a long request is only named")
	}
}

func TestRenderThread(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	line := 7
	roles := &Roles{Lookup: func(_ context.Context, login string) (string, error) {
		return map[string]string{"a": "write"}[login], nil
	}}
	entries := append(CommentEntries([]github.Comment{
		{ID: 2, Body: "second" + marker.Encode(marker.Marker{Kind: "ack"}), User: github.User{Login: "g[bot]", Type: "Bot"}, CreatedAt: now.Add(time.Hour)},
		{ID: 1, Body: "first", User: github.User{Login: "a"}, CreatedAt: now},
		{ID: 3, Body: "the request", User: github.User{Login: "a"}, CreatedAt: now},
	}, 3), ReviewEntries(nil, []github.ReviewComment{{Body: "here", User: github.User{Login: "b"}, Path: "x.go", Line: &line, DiffHunk: "@@ x", CreatedAt: now.Add(2 * time.Hour)}})...)
	text := RenderThread(context.Background(), "T", entries, roles)
	first, second, third := strings.Index(text, "first"), strings.Index(text, "second"), strings.Index(text, "here")
	if first < 0 || second < first || third < second {
		t.Fatalf("order:\n%s", text)
	}
	for _, want := range []string{"@a (write)", "@g[bot] (bot)", "On `x.go:7`", "```diff\n@@ x\n```"} {
		if !strings.Contains(text, want) {
			t.Errorf("thread lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "the request") || strings.Contains(text, "codeflower-gardener {") {
		t.Errorf("skipped comment or marker shown:\n%s", text)
	}
}
