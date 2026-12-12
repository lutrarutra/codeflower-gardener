package plan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/fakegh"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

const repo = "owner/repo"

const baseConfig = `version: 1
defaults:
  agent: claude
  model: opus
limits:
  runs_per_thread: 2
tasks:
  deps:
    schedule: "0 10 * * *"
    prompt: .github/gardener/deps.md
  audit:
    schedule: "0 3 * * *"
    prompt: .github/gardener/audit.md
  bump:
    schedule: "0 10 * * *"
    prompt: .github/gardener/deps.md
    check: ./latest.sh
issues:
  enabled: true
  prompt: .github/gardener/issue.md
  effort: max
  access: {permission: maintain}
replies:
  effort: low
`

type fixture struct {
	gh      *fakegh.GitHub
	planner *Planner
	env     map[string]string
}

func setup(t *testing.T, configText string) *fixture {
	t.Helper()
	gh := fakegh.New()
	gh.Files[config.Path] = configText
	gh.Files[".github/gardener/deps.md"] = "Update the dependencies."
	gh.Files[".github/gardener/audit.md"] = "Audit."
	gh.Files[".github/gardener/issue.md"] = "Add a test."
	gh.Roles = map[string]string{"maintainer": "maintain", "writer": "write", "reader": "read"}
	f := &fixture{gh: gh, env: map[string]string{"ANTHROPIC_API_KEY": "key"}}
	f.planner = &Planner{
		API: gh, Repo: repo, Bot: gh.Bot.Login, RunURL: "https://github.test/run/1", Out: t.TempDir(),
		// No network in tests: an unreachable provider is only a warning.
		Checker: &preflight.Checker{Getenv: func(name string) string { return f.env[name] }, Endpoints: map[string]string{"claude": "http://127.0.0.1:1", "codex": "http://127.0.0.1:1"}},
		Now:     func() time.Time { return gh.Now },
	}
	return f
}

func user(login string) github.User { return github.User{Login: login, Type: "User"} }

func (f *fixture) plan(t *testing.T, e event.Event) Result {
	t.Helper()
	result, err := f.planner.Plan(context.Background(), e)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return result
}

func ids(result Result) string {
	var out []string
	for _, r := range result.Runs {
		out = append(out, r.ID)
	}
	return strings.Join(out, ",")
}

func TestScheduleRunsTheDueTasks(t *testing.T) {
	f := setup(t, baseConfig)
	result := f.plan(t, event.Event{Kind: event.Schedule})
	if got := ids(result); got != "task-bump,task-deps" {
		t.Fatalf("runs %q, notes %v", got, result.Notes)
	}
	r, err := run.Read(f.planner.Out, "task-deps")
	if err != nil {
		t.Fatal(err)
	}
	if r.Ref != "main" || r.Branch != "gardener/deps" || r.Settings.Agent != "claude" || r.Settings.Model != "opus" || r.Output != "pull-request" {
		t.Fatalf("run %+v", r)
	}
	text, _ := os.ReadFile(filepath.Join(f.planner.Out, "task-deps", "prompt.md"))
	if string(text) != "Update the dependencies." {
		t.Fatalf("prompt source %q", text)
	}
}

func TestScheduleSkipsATaskWithAnOpenPR(t *testing.T) {
	f := setup(t, baseConfig)
	f.gh.AddPR(7, "gardener/deps", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "deps"}), "open", repo)
	held := f.gh.AddPR(8, "gardener/bump", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "bump", Target: "1.2.0"}), "open", repo)
	closed := f.gh.AddPR(6, "gardener/bump", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "bump", Target: "1.1.0"}), "closed", repo)
	_ = closed
	result := f.plan(t, event.Event{Kind: event.Schedule})
	if got := ids(result); got != "task-bump" {
		t.Fatalf("runs %q, notes %v", got, result.Notes)
	}
	r, _ := run.Read(f.planner.Out, "task-bump")
	if r.Target != "1.2.0" || len(r.Declined) != 1 || r.Declined[0] != "1.1.0" {
		t.Fatalf("a checked task carries the open target and the declined ones: %+v", r)
	}
	held.Labels = []github.Label{{Name: NeedsDecision}}
	f.planner.Out = t.TempDir()
	if result := f.plan(t, event.Event{Kind: event.Schedule}); len(result.Runs) != 0 {
		t.Fatalf("a PR waiting for a decision holds its task: %v", ids(result))
	}
}

func TestDispatchForcesATask(t *testing.T) {
	f := setup(t, baseConfig)
	f.gh.AddPR(7, "gardener/audit", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "audit"}), "open", repo)
	if got := ids(f.plan(t, event.Event{Kind: event.Dispatch, Task: "audit"})); got != "task-audit" {
		t.Fatalf("runs %q", got)
	}
	if _, err := f.planner.Plan(context.Background(), event.Event{Kind: event.Dispatch, Task: "nope"}); err == nil || !strings.Contains(err.Error(), "no task") {
		t.Fatalf("unknown task: %v", err)
	}
}

func TestTaskWithoutCredentialFails(t *testing.T) {
	f := setup(t, baseConfig)
	f.env = map[string]string{}
	result := f.plan(t, event.Event{Kind: event.Dispatch, Task: "deps"})
	if len(result.Runs) != 0 || len(result.Failures) != 1 || !strings.Contains(result.Failures[0], "ANTHROPIC_API_KEY") {
		t.Fatalf("%+v", result)
	}
}

func TestDoctor(t *testing.T) {
	f := setup(t, baseConfig)
	delete(f.gh.Files, ".github/gardener/audit.md")
	result := f.plan(t, event.Event{Kind: event.Dispatch, Task: "doctor"})
	if len(result.Runs) != 0 {
		t.Fatal("doctor starts no run")
	}
	if len(result.Failures) != 1 || !strings.Contains(result.Failures[0], "audit.md") {
		t.Fatalf("failures %v", result.Failures)
	}
	if !strings.Contains(strings.Join(result.Notes, "\n"), "claude:") {
		t.Fatalf("notes %v", result.Notes)
	}
}

func issueEvent(sender string) event.Event {
	return event.Event{Kind: event.IssueLabeled, Number: 12, Label: "gardener", Sender: user(sender)}
}

func addIssue(f *fixture) {
	f.gh.IssuesByNumber[12] = &github.Issue{Number: 12, Title: "Crash on empty input", Body: "It crashes.", State: "open", User: user("outsider")}
	f.gh.CommentsOn[12] = []github.Comment{{ID: 1, Body: "Same here", User: user("reader"), CreatedAt: f.gh.Now.Add(-time.Hour)}}
}

func TestIssueRun(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	result := f.plan(t, issueEvent("maintainer"))
	if ids(result) != "issue-12" {
		t.Fatalf("runs %q, notes %v", ids(result), result.Notes)
	}
	r, _ := run.Read(f.planner.Out, "issue-12")
	if r.Settings.Effort != "max" || r.Branch != "gardener/issue-12" || r.Ack == 0 || r.Thread != 12 || r.Sender != "maintainer" {
		t.Fatalf("run %+v", r)
	}
	contextDir := run.ContextDirectory(f.planner.Out, "issue-12")
	issue, _ := os.ReadFile(filepath.Join(contextDir, "issue.md"))
	thread, _ := os.ReadFile(filepath.Join(contextDir, "thread.md"))
	if !strings.Contains(string(issue), "@outsider (none)") || !strings.Contains(string(thread), "@reader (read)") {
		t.Fatalf("authors and roles:\n%s\n%s", issue, thread)
	}
	extra, _ := os.ReadFile(filepath.Join(f.planner.Out, "issue-12", "prompt.md"))
	if string(extra) != "Add a test." {
		t.Fatalf("issues.prompt %q", extra)
	}
	if len(f.gh.Reactions) != 1 || f.gh.Reactions[0] != "issue#12:eyes" {
		t.Fatalf("reactions %v", f.gh.Reactions)
	}
	comments := f.gh.BotComments(12)
	if len(comments) != 1 || !strings.Contains(comments[0], "Working on it") {
		t.Fatalf("acknowledgement %v", comments)
	}
}

func TestIssueAccess(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	// A collaborator without the role is told why.
	if result := f.plan(t, issueEvent("writer")); len(result.Runs) != 0 {
		t.Fatal("a writer may not start issue runs when maintain is required")
	}
	if comments := f.gh.BotComments(12); len(comments) != 1 || !strings.Contains(comments[0], "needs the maintain role") {
		t.Fatalf("explanation %v", comments)
	}
	// Outsiders and readers are not answered.
	for _, login := range []string{"reader", "stranger"} {
		if result := f.plan(t, issueEvent(login)); len(result.Runs) != 0 {
			t.Fatalf("%s started a run", login)
		}
	}
	if comments := f.gh.BotComments(12); len(comments) != 1 {
		t.Fatalf("outsiders must not get answers: %v", comments)
	}
	// Bots never start runs.
	if result := f.plan(t, event.Event{Kind: event.IssueLabeled, Number: 12, Label: "gardener", Sender: github.User{Login: "x[bot]", Type: "Bot"}}); len(result.Runs) != 0 {
		t.Fatal("a bot started a run")
	}
}

func TestIssueUsersList(t *testing.T) {
	f := setup(t, strings.Replace(baseConfig, "access: {permission: maintain}", "access: {permission: write, users: [writer]}", 1))
	addIssue(f)
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("only listed users may start runs")
	}
	if result := f.plan(t, issueEvent("writer")); ids(result) != "issue-12" {
		t.Fatalf("the listed user: %v", result.Notes)
	}
}

func TestIssueSwitches(t *testing.T) {
	f := setup(t, strings.Replace(baseConfig, "enabled: true", "enabled: false", 1))
	addIssue(f)
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("issues.enabled: false")
	}
	f = setup(t, baseConfig)
	addIssue(f)
	other := issueEvent("maintainer")
	other.Label = "bug"
	if result := f.plan(t, other); len(result.Runs) != 0 {
		t.Fatal("another label started a run")
	}
	comment := event.Event{Kind: event.IssueComment, Number: 12, CommentID: 55, CommentKind: "issue", Body: "thoughts?", Sender: user("maintainer")}
	if result := f.plan(t, comment); len(result.Runs) != 0 {
		t.Fatal("a comment without the mention started a run")
	}
	comment.Body = "@codeflower-gardener please fix this"
	if result := f.plan(t, comment); ids(result) != "issue-12" {
		t.Fatalf("a mention: %v", result.Notes)
	}
}

func TestIssueLimitIsSaidOnce(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	for range 2 {
		f.planner.Out = t.TempDir()
		if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 1 {
			t.Fatalf("within the limit: %v", result.Notes)
		}
	}
	for range 2 {
		if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
			t.Fatal("over runs_per_thread")
		}
	}
	limits := 0
	for _, body := range f.gh.BotComments(12) {
		if m, _ := marker.Find(body); m.Kind == "limit" {
			limits++
		}
	}
	if limits != 1 {
		t.Fatalf("the limit was said %d times", limits)
	}
}

func TestIssueWithoutCredentialExplains(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	f.env = map[string]string{}
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("started without a credential")
	}
	comments := f.gh.BotComments(12)
	if len(comments) != 1 || !strings.Contains(comments[0], "cannot start") || !strings.Contains(comments[0], "ANTHROPIC_API_KEY") {
		t.Fatalf("explanation %v", comments)
	}
}

func gardenerPR(f *fixture, number int) *github.PullRequest {
	body := "Summary.\n" + marker.Encode(marker.Marker{Kind: "task", Task: "deps", Agent: "codex", Model: "gpt-6", Effort: "high"})
	return f.gh.AddPR(number, "gardener/deps", f.gh.Bot.Login, body, "open", repo)
}

func TestReplyRun(t *testing.T) {
	f := setup(t, baseConfig)
	f.env["OPENAI_API_KEY"] = "key"
	gardenerPR(f, 20)
	f.gh.CommentsOn[20] = []github.Comment{{ID: 70, Body: "Earlier summary" + marker.Encode(marker.Marker{Kind: "ack", Run: "x"}), User: f.gh.Bot, CreatedAt: f.gh.Now.Add(-2 * time.Hour)}}
	line := 14
	f.gh.ReviewCommentsOn[20] = []github.ReviewComment{{ID: 81, PullRequestReviewID: 9, Body: "Use a constant", User: user("writer"), Path: "src/a.go", Line: &line, DiffHunk: "@@ -1 +1 @@\n-x\n+y", CreatedAt: f.gh.Now}}
	f.gh.ReviewsOn[20] = []github.Review{{ID: 9, Body: "", State: "CHANGES_REQUESTED", User: user("writer"), SubmittedAt: f.gh.Now}}
	result := f.plan(t, event.Event{Kind: event.PRReview, Number: 20, CommentID: 9, CommentKind: "review", ReviewState: "changes_requested", Sender: user("writer")})
	if ids(result) != "reply-20-9" {
		t.Fatalf("runs %q, notes %v", ids(result), result.Notes)
	}
	r, _ := run.Read(f.planner.Out, "reply-20-9")
	if r.Settings.Agent != "codex" || r.Settings.Model != "gpt-6" || r.Settings.Effort != "low" {
		t.Fatalf("the PR's agent and model, replies' effort: %+v", r.Settings)
	}
	if r.Ref != "gardener/deps" || r.HeadSHA != "headsha" || r.Request != "" {
		t.Fatalf("run %+v", r)
	}
	contextDir := run.ContextDirectory(f.planner.Out, r.ID)
	request, _ := os.ReadFile(filepath.Join(contextDir, "request.md"))
	thread, _ := os.ReadFile(filepath.Join(contextDir, "thread.md"))
	task, _ := os.ReadFile(filepath.Join(contextDir, "task.md"))
	if !strings.Contains(string(request), "src/a.go:14") || !strings.Contains(string(request), "Use a constant") {
		t.Fatalf("request.md:\n%s", request)
	}
	if !strings.Contains(string(thread), "Earlier summary") || strings.Contains(string(thread), "codeflower-gardener {") {
		t.Fatalf("thread.md keeps the summaries and drops the markers:\n%s", thread)
	}
	if string(task) != "Update the dependencies." {
		t.Fatalf("task.md %q", task)
	}
}

func TestReplyIgnoresOtherPRs(t *testing.T) {
	f := setup(t, baseConfig)
	f.gh.AddPR(30, "feature", "writer", "no marker", "open", repo)
	f.gh.AddPR(31, "gardener/deps", "writer", marker.Encode(marker.Marker{Kind: "task", Task: "deps"}), "open", repo)
	f.gh.AddPR(32, "gardener/deps", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "deps"}), "open", "fork/repo")
	for _, number := range []int{30, 31, 32} {
		e := event.Event{Kind: event.PRComment, Number: number, CommentID: 5, CommentKind: "issue", Body: "@codeflower-gardener go", Sender: user("writer")}
		if result := f.plan(t, e); len(result.Runs) != 0 {
			t.Fatalf("#%d: %v", number, result.Notes)
		}
	}
}

func TestReplyNeedsTheMention(t *testing.T) {
	f := setup(t, baseConfig)
	gardenerPR(f, 20)
	f.env["OPENAI_API_KEY"] = "key"
	e := event.Event{Kind: event.PRComment, Number: 20, CommentID: 5, CommentKind: "issue", Body: "looks good", Sender: user("writer")}
	if result := f.plan(t, e); len(result.Runs) != 0 {
		t.Fatal("no mention")
	}
	review := event.Event{Kind: event.PRReview, Number: 20, CommentID: 6, CommentKind: "review", ReviewState: "approved", Sender: user("writer")}
	if result := f.plan(t, review); len(result.Runs) != 0 {
		t.Fatal("an approval is no request")
	}
	e.Body = "@codeflower-gardener rename it"
	result := f.plan(t, e)
	if ids(result) != "reply-20-5" {
		t.Fatalf("%v", result.Notes)
	}
	if r, _ := run.Read(f.planner.Out, "reply-20-5"); r.Request != "@codeflower-gardener rename it" {
		t.Fatalf("request %q", r.Request)
	}
	if f.gh.Reactions[len(f.gh.Reactions)-1] != "issue:5:eyes" {
		t.Fatalf("reactions %v", f.gh.Reactions)
	}
}

func TestIssueWithOpenPRContinuesThere(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	body := marker.Encode(marker.Marker{Kind: "issue", Issue: 12, Agent: "claude", Model: "opus", Effort: "max"})
	f.gh.AddPR(40, "gardener/issue-12", f.gh.Bot.Login, body, "open", repo)
	result := f.plan(t, issueEvent("maintainer"))
	if len(result.Runs) != 1 || result.Runs[0].Kind != run.KindReply || result.Runs[0].PR != 40 {
		t.Fatalf("runs %+v, notes %v", result.Runs, result.Notes)
	}
	contextDir := run.ContextDirectory(f.planner.Out, result.Runs[0].ID)
	if _, err := os.Stat(filepath.Join(contextDir, "issue-thread.md")); err != nil {
		t.Fatal("the issue's discussion goes with the reply")
	}
	if !strings.Contains(result.Runs[0].Request, "labelled issue #12 again") {
		t.Fatalf("request %q", result.Runs[0].Request)
	}
}

func TestNoConfig(t *testing.T) {
	f := setup(t, baseConfig)
	delete(f.gh.Files, config.Path)
	addIssue(f)
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("ran without a config")
	}
	if _, err := f.planner.Plan(context.Background(), event.Event{Kind: event.Schedule}); err == nil {
		t.Fatal("a schedule without a config is an error")
	}
}
