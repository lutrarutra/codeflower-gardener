package plan

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/chats"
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
	store   *chats.Store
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
	f := &fixture{gh: gh, env: map[string]string{"ANTHROPIC_API_KEY": "key"}, store: &chats.Store{Root: t.TempDir()}}
	f.planner = &Planner{
		API: gh, Repo: repo, Bot: gh.Bot.Login, Chats: f.store,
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

// started records a chat whose session exists.
func (f *fixture) started(t *testing.T, chat chats.Chat) {
	t.Helper()
	chat.Repo = repo
	if chat.TaskFolder == "" {
		chat.TaskFolder = "/projects/gardener-owner-repo/tasks/x"
	}
	if err := f.store.Save(&chat); err != nil {
		t.Fatal(err)
	}
}

func chatsOf(result Result) string {
	var out []string
	for _, r := range result.Runs {
		out = append(out, r.Kind+":"+r.Chat)
	}
	return strings.Join(out, ",")
}

func byTask(result Result, task string) run.Run {
	for _, r := range result.Runs {
		if r.Task == task {
			return r
		}
	}
	return run.Run{}
}

func schedule(f *fixture) event.Event {
	return event.Scheduled(repo, f.gh.Now.Add(-30*time.Minute))
}

func TestScheduleRunsTheDueTasks(t *testing.T) {
	f := setup(t, baseConfig)
	result := f.plan(t, schedule(f))
	if got := chatsOf(result); got != "task:task-bump-20261212-1023,task:task-deps-20261212-1023" {
		t.Fatalf("runs %q, notes %v", got, result.Notes)
	}
	r := byTask(result, "deps")
	if r.Repo != repo || r.Ref != "main" || r.Branch != "gardener/deps" || r.Settings.Agent != "claude" || r.Settings.Model != "opus" || r.Output != "pull-request" {
		t.Fatalf("run %+v", r)
	}
	if r.Source != "Update the dependencies." {
		t.Fatalf("prompt source %q", r.Source)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	// The minutes already looked at do not run again.
	if result := f.plan(t, event.Scheduled(repo, f.gh.Now)); len(result.Runs) != 0 {
		t.Fatalf("ran again: %v", chatsOf(result))
	}
}

func TestScheduleSkipsATaskWithAnOpenPR(t *testing.T) {
	f := setup(t, baseConfig)
	f.gh.AddPR(7, "gardener/deps", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "deps"}), "open", repo)
	held := f.gh.AddPR(8, "gardener/bump", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "bump", Target: "1.2.0"}), "open", repo)
	f.gh.AddPR(6, "gardener/bump", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "bump", Target: "1.1.0"}), "closed", repo)
	result := f.plan(t, schedule(f))
	if len(result.Runs) != 1 || result.Runs[0].Task != "bump" {
		t.Fatalf("runs %q, notes %v", chatsOf(result), result.Notes)
	}
	r := result.Runs[0]
	if r.Target != "1.2.0" || len(r.Declined) != 1 || r.Declined[0] != "1.1.0" {
		t.Fatalf("a checked task carries the open target and the declined ones: %+v", r)
	}
	held.Labels = []github.Label{{Name: NeedsDecision}}
	if result := f.plan(t, schedule(f)); len(result.Runs) != 0 {
		t.Fatalf("a PR waiting for a decision holds its task: %v", chatsOf(result))
	}
}

func TestDispatchForcesATask(t *testing.T) {
	f := setup(t, baseConfig)
	f.gh.AddPR(7, "gardener/audit", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "audit"}), "open", repo)
	if got := chatsOf(f.plan(t, event.Dispatched(repo, "audit"))); got != "task:task-audit-20261212-1023" {
		t.Fatalf("runs %q", got)
	}
	if _, err := f.planner.Plan(context.Background(), event.Dispatched(repo, "nope")); err == nil || !strings.Contains(err.Error(), "no task") {
		t.Fatalf("unknown task: %v", err)
	}
}

func TestTaskWithoutAKeyUsesTheProjectSignIn(t *testing.T) {
	f := setup(t, baseConfig)
	f.env = map[string]string{}
	if result := f.plan(t, event.Dispatched(repo, "deps")); len(result.Runs) != 1 {
		t.Fatalf("%+v", result)
	}
	f.env = map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-api03-x"}
	result := f.plan(t, event.Dispatched(repo, "deps"))
	if len(result.Runs) != 0 || len(result.Failures) != 1 || !strings.Contains(result.Failures[0], "setup-token") {
		t.Fatalf("a malformed token: %+v", result)
	}
}

func TestDoctor(t *testing.T) {
	f := setup(t, baseConfig)
	delete(f.gh.Files, ".github/gardener/audit.md")
	result := f.plan(t, event.Dispatched(repo, "doctor"))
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
	return event.Event{Kind: event.IssueLabeled, Repo: repo, Number: 12, Label: "gardener", Sender: user(sender)}
}

func addIssue(f *fixture) {
	f.gh.IssuesByNumber[12] = &github.Issue{Number: 12, Title: "Crash on empty input", Body: "It crashes.", State: "open", User: user("outsider")}
	f.gh.CommentsOn[12] = []github.Comment{{ID: 1, Body: "Same here", User: user("reader"), CreatedAt: f.gh.Now.Add(-time.Hour)}}
}

func TestIssueStartsAChat(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	result := f.plan(t, issueEvent("maintainer"))
	if chatsOf(result) != "issue:issue-12" {
		t.Fatalf("runs %q, notes %v", chatsOf(result), result.Notes)
	}
	r := result.Runs[0]
	if r.Settings.Effort != "max" || r.Branch != "gardener/issue-12" || r.Ack == 0 || r.Thread != 12 || r.Sender() != "maintainer" {
		t.Fatalf("run %+v", r)
	}
	if !strings.Contains(r.Files["issue.md"], "@outsider (none)") || !strings.Contains(r.Files["thread.md"], "@reader (read)") {
		t.Fatalf("authors and roles:\n%s\n%s", r.Files["issue.md"], r.Files["thread.md"])
	}
	if r.Source != "Add a test." {
		t.Fatalf("issues.prompt %q", r.Source)
	}
	if len(f.gh.Reactions) != 1 || f.gh.Reactions[0] != "issue#12:eyes" {
		t.Fatalf("reactions %v", f.gh.Reactions)
	}
	comments := f.gh.BotComments(12)
	if len(comments) != 1 || !strings.Contains(comments[0], "Working on it") {
		t.Fatalf("acknowledgement %v", comments)
	}
	if m, _ := marker.Find(comments[0]); m.Kind != "ack" || m.Chat != "issue-12" || m.Run != r.ID {
		t.Fatalf("ack marker %+v", m)
	}
}

func TestIssueMentionContinuesItsChat(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	// The agent asked a question in the issue's chat; the answer mentions
	// the gardener.
	f.started(t, chats.Chat{ID: "issue-12", Kind: run.KindIssue, Issue: 12, Branch: "gardener/issue-12", Agent: "codex", Model: "gpt-6", Effort: "high"})
	f.env["OPENAI_API_KEY"] = "key"
	comment := event.Event{Kind: event.IssueComment, Repo: repo, Number: 12, CommentID: 55, CommentKind: "issue", Body: "@codeflower-gardener yes, the CLI", Sender: user("maintainer")}
	result := f.plan(t, comment)
	if chatsOf(result) != "followup:issue-12" {
		t.Fatalf("runs %q, notes %v", chatsOf(result), result.Notes)
	}
	r := result.Runs[0]
	if r.Settings.Agent != "codex" || r.Settings.Model != "gpt-6" || r.Settings.Effort != "low" {
		t.Fatalf("the chat's agent and model, replies' effort: %+v", r.Settings)
	}
	if r.Ref != "main" || r.PR != 0 || r.Thread != 12 || r.Ack == 0 || len(r.Files) != 0 {
		t.Fatalf("run %+v", r)
	}
	if comments := f.gh.BotComments(12); !strings.Contains(comments[len(comments)-1], "Continuing the chat") {
		t.Fatalf("acknowledgement %v", comments)
	}
}

func TestAChatThatNeverStartedIsStartedAgain(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	f.store.Save(&chats.Chat{ID: "issue-12", Repo: repo, Kind: run.KindIssue})
	if result := f.plan(t, issueEvent("maintainer")); chatsOf(result) != "issue:issue-12" {
		t.Fatalf("runs %q", chatsOf(result))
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
	if result := f.plan(t, event.Event{Kind: event.IssueLabeled, Repo: repo, Number: 12, Label: "gardener", Sender: github.User{Login: "x[bot]", Type: "Bot"}}); len(result.Runs) != 0 {
		t.Fatal("a bot started a run")
	}
}

func TestIssueUsersList(t *testing.T) {
	f := setup(t, strings.Replace(baseConfig, "access: {permission: maintain}", "access: {permission: write, users: [writer]}", 1))
	addIssue(f)
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("only listed users may start runs")
	}
	if result := f.plan(t, issueEvent("writer")); chatsOf(result) != "issue:issue-12" {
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
	comment := event.Event{Kind: event.IssueComment, Repo: repo, Number: 12, CommentID: 55, CommentKind: "issue", Body: "thoughts?", Sender: user("maintainer")}
	if result := f.plan(t, comment); len(result.Runs) != 0 {
		t.Fatal("a comment without the mention started a run")
	}
	comment.Body = "@codeflower-gardener please fix this"
	if result := f.plan(t, comment); chatsOf(result) != "issue:issue-12" {
		t.Fatalf("a mention: %v", result.Notes)
	}
}

func TestIssueLimitIsSaidOnce(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	for range 2 {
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

func TestIssueWithARejectedCredentialExplains(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	f.env = map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "not-a-token"}
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("started with a malformed token")
	}
	comments := f.gh.BotComments(12)
	if len(comments) != 1 || !strings.Contains(comments[0], "cannot start") || !strings.Contains(comments[0], "doctor") {
		t.Fatalf("explanation %v", comments)
	}
}

func gardenerPR(f *fixture, number int, chat string) *github.PullRequest {
	body := "Summary.\n" + marker.Encode(marker.Marker{Kind: "task", Task: "deps", Agent: "codex", Model: "gpt-6", Effort: "high", Chat: chat})
	return f.gh.AddPR(number, "gardener/deps", f.gh.Bot.Login, body, "open", repo)
}

func TestPRMentionContinuesTheChatThatMadeIt(t *testing.T) {
	f := setup(t, baseConfig)
	f.env["OPENAI_API_KEY"] = "key"
	f.started(t, chats.Chat{ID: "task-deps-20261210-1000", Kind: run.KindTask, Task: "deps", Branch: "gardener/deps", Agent: "codex", Model: "gpt-6", Effort: "high"})
	gardenerPR(f, 20, "task-deps-20261210-1000")
	e := event.Event{Kind: event.PRComment, Repo: repo, Number: 20, CommentID: 5, CommentKind: "issue", Body: "@codeflower-gardener rename it", Sender: user("writer")}
	result := f.plan(t, e)
	if chatsOf(result) != "followup:task-deps-20261210-1000" {
		t.Fatalf("runs %q, notes %v", chatsOf(result), result.Notes)
	}
	r := result.Runs[0]
	if r.PR != 20 || r.Ref != "gardener/deps" || r.Branch != "gardener/deps" || r.Thread != 20 || r.Task != "deps" || r.Settings.Agent != "codex" {
		t.Fatalf("run %+v", r)
	}
	if f.gh.Reactions[len(f.gh.Reactions)-1] != "issue:5:eyes" {
		t.Fatalf("reactions %v", f.gh.Reactions)
	}
}

func TestPRWithoutItsChatStartsOneFromTheDiscussion(t *testing.T) {
	f := setup(t, strings.Replace(baseConfig, "runs_per_thread: 2", "runs_per_thread: 3", 1))
	f.env["OPENAI_API_KEY"] = "key"
	gardenerPR(f, 20, "task-deps-gone")
	f.gh.CommentsOn[20] = []github.Comment{{ID: 70, Body: "Earlier summary" + marker.Encode(marker.Marker{Kind: "ack", Run: "x"}), User: f.gh.Bot, CreatedAt: f.gh.Now.Add(-2 * time.Hour)}}
	line := 14
	f.gh.ReviewCommentsOn[20] = []github.ReviewComment{{ID: 81, PullRequestReviewID: 9, Body: "Use a constant", User: user("writer"), Path: "src/a.go", Line: &line, DiffHunk: "@@ -1 +1 @@\n-x\n+y", CreatedAt: f.gh.Now}}
	f.gh.ReviewsOn[20] = []github.Review{{ID: 9, Body: "", State: "CHANGES_REQUESTED", User: user("writer"), SubmittedAt: f.gh.Now}}
	result := f.plan(t, event.Event{Kind: event.PRReview, Repo: repo, Number: 20, CommentID: 9, CommentKind: "review", ReviewState: "changes_requested", Sender: user("writer")})
	if chatsOf(result) != "reply:pr-20" {
		t.Fatalf("runs %q, notes %v", chatsOf(result), result.Notes)
	}
	r := result.Runs[0]
	if r.Settings.Agent != "codex" || r.Settings.Model != "gpt-6" || r.Settings.Effort != "low" {
		t.Fatalf("the PR's agent and model, replies' effort: %+v", r.Settings)
	}
	if r.Ref != "gardener/deps" || r.Request != "" {
		t.Fatalf("run %+v", r)
	}
	if !strings.Contains(r.Files["request.md"], "src/a.go:14") || !strings.Contains(r.Files["request.md"], "Use a constant") {
		t.Fatalf("request.md:\n%s", r.Files["request.md"])
	}
	if !strings.Contains(r.Files["thread.md"], "Earlier summary") || strings.Contains(r.Files["thread.md"], "codeflower-gardener {") {
		t.Fatalf("thread.md keeps the summaries and drops the markers:\n%s", r.Files["thread.md"])
	}
	if r.Files["task.md"] != "Update the dependencies." {
		t.Fatalf("task.md %q", r.Files["task.md"])
	}
	// Once that chat started, the next mention continues it.
	f.started(t, chats.Chat{ID: "pr-20", Kind: run.KindReply, PR: 20, Branch: "gardener/deps", Agent: "codex"})
	e := event.Event{Kind: event.PRComment, Repo: repo, Number: 20, CommentID: 6, CommentKind: "issue", Body: "@codeflower-gardener and the docs", Sender: user("writer")}
	if got := chatsOf(f.plan(t, e)); got != "followup:pr-20" {
		t.Fatalf("runs %q, notes %v", got, f.plan(t, e).Notes)
	}
}

func TestReplyIgnoresOtherPRs(t *testing.T) {
	f := setup(t, baseConfig)
	f.gh.AddPR(30, "feature", "writer", "no marker", "open", repo)
	f.gh.AddPR(31, "gardener/deps", "writer", marker.Encode(marker.Marker{Kind: "task", Task: "deps"}), "open", repo)
	f.gh.AddPR(32, "gardener/deps", f.gh.Bot.Login, marker.Encode(marker.Marker{Kind: "task", Task: "deps"}), "open", "fork/repo")
	for _, number := range []int{30, 31, 32} {
		e := event.Event{Kind: event.PRComment, Repo: repo, Number: number, CommentID: 5, CommentKind: "issue", Body: "@codeflower-gardener go", Sender: user("writer")}
		if result := f.plan(t, e); len(result.Runs) != 0 {
			t.Fatalf("#%d: %v", number, result.Notes)
		}
	}
}

func TestReplyNeedsTheMention(t *testing.T) {
	f := setup(t, baseConfig)
	gardenerPR(f, 20, "")
	f.env["OPENAI_API_KEY"] = "key"
	e := event.Event{Kind: event.PRComment, Repo: repo, Number: 20, CommentID: 5, CommentKind: "issue", Body: "looks good", Sender: user("writer")}
	if result := f.plan(t, e); len(result.Runs) != 0 {
		t.Fatal("no mention")
	}
	review := event.Event{Kind: event.PRReview, Repo: repo, Number: 20, CommentID: 6, CommentKind: "review", ReviewState: "approved", Sender: user("writer")}
	if result := f.plan(t, review); len(result.Runs) != 0 {
		t.Fatal("an approval is no request")
	}
	e.Body = "@codeflower-gardener rename it"
	result := f.plan(t, e)
	if chatsOf(result) != "reply:pr-20" {
		t.Fatalf("%v", result.Notes)
	}
	if result.Runs[0].Request != "@codeflower-gardener rename it" {
		t.Fatalf("request %q", result.Runs[0].Request)
	}
}

func TestIssueWithOpenPRContinuesThere(t *testing.T) {
	f := setup(t, baseConfig)
	addIssue(f)
	f.started(t, chats.Chat{ID: "issue-12", Kind: run.KindIssue, Issue: 12, Branch: "gardener/issue-12", Agent: "claude", Model: "opus", Effort: "max"})
	body := marker.Encode(marker.Marker{Kind: "issue", Issue: 12, Agent: "claude", Model: "opus", Effort: "max", Chat: "issue-12"})
	f.gh.AddPR(40, "gardener/issue-12", f.gh.Bot.Login, body, "open", repo)
	result := f.plan(t, issueEvent("maintainer"))
	if chatsOf(result) != "followup:issue-12" || result.Runs[0].PR != 40 || result.Runs[0].Issue != 12 {
		t.Fatalf("runs %+v, notes %v", result.Runs, result.Notes)
	}
	if !strings.Contains(result.Runs[0].Request, "labelled issue #12 again") {
		t.Fatalf("request %q", result.Runs[0].Request)
	}
}

func TestRunsCarryTheConcurrencyLimit(t *testing.T) {
	f := setup(t, strings.Replace(baseConfig, "runs_per_thread: 2", "runs_per_thread: 2\n  concurrent: 1", 1))
	result := f.plan(t, event.Dispatched(repo, "deps"))
	if len(result.Runs) != 1 || result.Runs[0].Concurrent != 1 {
		t.Fatalf("%+v", result.Runs)
	}
}

func TestNoConfig(t *testing.T) {
	f := setup(t, baseConfig)
	delete(f.gh.Files, config.Path)
	addIssue(f)
	if result := f.plan(t, issueEvent("maintainer")); len(result.Runs) != 0 {
		t.Fatal("ran without a config")
	}
	if result := f.plan(t, schedule(f)); len(result.Runs) != 0 || len(result.Notes) != 0 {
		t.Fatal("a repository without a config has no schedule, quietly")
	}
	if _, err := f.planner.Plan(context.Background(), event.Dispatched(repo, "deps")); err == nil {
		t.Fatal("a dispatch without a config is an error")
	}
}
