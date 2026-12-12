package publish_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lutrarutra/codeflower-gardener/internal/agentrun"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/fakegh"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/publish"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// The agent and publish jobs end to end, with real git and a fake codeflower
// that changes the repository the way an agent would.

func git(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// fakeCodeflower writes a codeflower that runs SCRIPT with the code folder as
// $CODE and the output folder as $OUT, and records its arguments.
func fakeCodeflower(t *testing.T, script string) (string, string) {
	t.Helper()
	directory := t.TempDir()
	argsFile := filepath.Join(directory, "args")
	path := filepath.Join(directory, "codeflower")
	text := `#!/bin/sh
printf '%s\n' "$@" > ` + argsFile + `
while [ $# -gt 0 ]; do
  case "$1" in
    --code) CODE="$2"; shift ;;
    --output) OUT="$2"; shift ;;
    --prompt) PROMPT="$2"; shift ;;
  esac
  shift
done
test -n "$CODEFLOWER_CONFIG" || exit 9
` + script + "\n"
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, argsFile
}

type world struct {
	origin, checkout, publishCheckout, plan string
	gh                                      *fakegh.GitHub
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{origin: filepath.Join(root, "origin.git"), checkout: filepath.Join(root, "repo"), publishCheckout: filepath.Join(root, "publish"), plan: filepath.Join(root, "plan"), gh: fakegh.New()}
	git(t, root, "init", "--quiet", "--bare", "-b", "main", w.origin)
	seed := filepath.Join(root, "seed")
	git(t, root, "init", "--quiet", "-b", "main", seed)
	os.MkdirAll(filepath.Join(seed, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(seed, "main.go"), []byte("package main\n"), 0o644)
	os.WriteFile(filepath.Join(seed, ".github", "workflows", "ci.yml"), []byte("on: push\n"), 0o644)
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "--quiet", "-m", "init")
	git(t, seed, "remote", "add", "origin", w.origin)
	git(t, seed, "push", "--quiet", "origin", "main")
	git(t, root, "clone", "--quiet", w.origin, w.checkout)
	git(t, root, "clone", "--quiet", w.origin, w.publishCheckout)
	return w
}

func (w *world) agent(t *testing.T, r run.Run, script string) (agentrun.Status, string) {
	t.Helper()
	if err := run.Write(w.plan, r); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(run.ContextDirectory(w.plan, r.ID), 0o755)
	os.WriteFile(filepath.Join(run.Directory(w.plan, r.ID), "prompt.md"), []byte("Do the thing."), 0o644)
	codeflower, argsFile := fakeCodeflower(t, script)
	result := filepath.Join(t.TempDir(), "result")
	if _, err := agentrun.Check(context.Background(), w.plan, r.ID, w.checkout, result, io.Discard); err != nil {
		t.Fatal(err)
	}
	status, err := agentrun.Agent(context.Background(), agentrun.Options{
		PlanDir: w.plan, ID: r.ID, Repo: w.checkout, Work: t.TempDir(), ResultDir: result, Codeflower: codeflower,
		Checker: &preflight.Checker{Getenv: func(name string) string {
			if name == "ANTHROPIC_API_KEY" {
				return "key"
			}
			return ""
		}},
		Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(argsFile)
	_ = args
	return status, result
}

func (w *world) publish(t *testing.T, r run.Run, result string) publish.Outcome {
	t.Helper()
	p := &publish.Publisher{API: w.gh, Repo: w.publishCheckout, Bot: w.gh.Bot.Login, BotID: 42}
	git(t, w.publishCheckout, "fetch", "--quiet", "origin")
	outcome, err := p.Publish(context.Background(), r, result)
	if err != nil {
		t.Fatal(err)
	}
	return outcome
}

func taskRun() run.Run {
	return run.Run{ID: "task-deps", Kind: run.KindTask, Task: "deps", Ref: "main", Base: "main", Branch: "gardener/deps",
		Settings: config.Settings{Agent: "claude", Model: "opus", MaxRounds: 3}, Output: "pull-request", RunURL: "https://github.test/run/1"}
}

const editScript = `
echo 'func main() {}' >> "$CODE/main.go"
mkdir -p "$CODE/docs" && echo notes > "$CODE/docs/notes.md"
printf 'Added main.\n' > "$OUT/summary.md"
printf '{"title": "Add main", "changes": true}' > "$OUT/result.json"
`

func TestTaskOpensAPullRequest(t *testing.T) {
	w := newWorld(t)
	r := taskRun()
	status, result := w.agent(t, r, editScript)
	if !status.Changed || status.Exit != 0 || len(status.Files) != 2 {
		t.Fatalf("status %+v", status)
	}
	outcome := w.publish(t, r, result)
	if outcome.Failed || len(w.gh.PRs) != 1 {
		t.Fatalf("outcome %+v", outcome)
	}
	pr := w.gh.PRs[0]
	if pr.Title != "Add main" || pr.Head.Ref != "gardener/deps" || pr.Base.Ref != "main" || !strings.Contains(pr.Body, "Added main.") {
		t.Fatalf("PR %+v", pr)
	}
	if m, ok := marker.Find(pr.Body); !ok || m.Kind != "task" || m.Task != "deps" || m.Agent != "claude" || m.Model != "opus" {
		t.Fatalf("marker %+v", m)
	}
	if !pr.HasLabel(publish.Label) {
		t.Fatal("label")
	}
	// The branch holds one commit by the bot on top of main.
	log := git(t, w.publishCheckout, "log", "--format=%an <%ae>|%s", "origin/main..origin/gardener/deps")
	if log != "my-gardener[bot] <42+my-gardener[bot]@users.noreply.github.com>|Add main" {
		t.Fatalf("log %q", log)
	}
	if got := git(t, w.publishCheckout, "show", "origin/gardener/deps:docs/notes.md"); got != "notes" {
		t.Fatalf("pushed file %q", got)
	}

	// A second run updates the same pull request.
	git(t, w.checkout, "checkout", "--quiet", "--", ".")
	git(t, w.checkout, "clean", "-fdq")
	status, result = w.agent(t, r, editScript)
	if outcome := w.publish(t, r, result); outcome.Failed || len(w.gh.PRs) != 1 {
		t.Fatalf("second run: %+v, %d PRs", outcome, len(w.gh.PRs))
	}
}

func TestAgentCommitsAreIncluded(t *testing.T) {
	w := newWorld(t)
	r := taskRun()
	status, result := w.agent(t, r, `cd "$CODE" && echo x > committed.txt && git -c user.name=a -c user.email=a@a add -A && git -c user.name=a -c user.email=a@a commit -qm wip && echo y > loose.txt`)
	if strings.Join(status.Files, ",") != "committed.txt,loose.txt" {
		t.Fatalf("files %v", status.Files)
	}
	if outcome := w.publish(t, r, result); outcome.Failed {
		t.Fatalf("%+v", outcome)
	}
}

func TestWorkflowChangesAreRefused(t *testing.T) {
	w := newWorld(t)
	r := taskRun()
	_, result := w.agent(t, r, `echo 'on: pull_request_target' > "$CODE/.github/workflows/ci.yml"`)
	outcome := w.publish(t, r, result)
	if !outcome.Failed || !strings.Contains(outcome.Message, ".github/workflows/ci.yml") || len(w.gh.PRs) != 0 {
		t.Fatalf("%+v", outcome)
	}
}

func TestNoChangesPublishesNothing(t *testing.T) {
	w := newWorld(t)
	r := taskRun()
	_, result := w.agent(t, r, `printf 'All up to date.' > "$OUT/summary.md"`)
	if outcome := w.publish(t, r, result); outcome.Failed || len(w.gh.PRs) != 0 || !strings.Contains(outcome.Message, "All up to date.") {
		t.Fatalf("%+v", outcome)
	}
}

func TestTaskReportGoesToOneIssue(t *testing.T) {
	w := newWorld(t)
	r := taskRun()
	r.Task, r.ID, r.Output, r.Branch = "audit", "task-audit", "issue", "gardener/audit"
	_, result := w.agent(t, r, `printf 'Nothing serious.' > "$OUT/summary.md"`)
	w.publish(t, r, result)
	w.publish(t, r, result)
	if len(w.gh.IssuesByNumber) != 1 {
		t.Fatalf("%d issues", len(w.gh.IssuesByNumber))
	}
	for _, issue := range w.gh.IssuesByNumber {
		if !strings.Contains(issue.Body, "Nothing serious.") || len(w.gh.CommentsOn[issue.Number]) != 1 {
			t.Fatalf("issue %+v, comments %v", issue, w.gh.CommentsOn[issue.Number])
		}
	}
}

func TestFailedRunIsReportedOnItsThread(t *testing.T) {
	w := newWorld(t)
	ack, _ := w.gh.CreateComment(context.Background(), 12, "Working on it"+marker.Encode(marker.Marker{Kind: "ack", Run: "issue-12"}))
	r := run.Run{ID: "issue-12", Kind: run.KindIssue, Issue: 12, Ref: "main", Base: "main", Branch: "gardener/issue-12",
		Settings: config.Settings{Agent: "claude", MaxRounds: 1, Timeout: config.Duration(600e9)}, Thread: 12, Ack: ack.ID, Title: "Crash"}
	_, result := w.agent(t, r, `exit 130`)
	outcome := w.publish(t, r, result)
	if !outcome.Failed || !strings.Contains(w.gh.CommentsOn[12][0].Body, "time limit (10m0s)") {
		t.Fatalf("%+v / %v", outcome, w.gh.CommentsOn[12])
	}
}

func TestIssueRunOpensAPRThatClosesTheIssue(t *testing.T) {
	w := newWorld(t)
	ack, _ := w.gh.CreateComment(context.Background(), 12, "Working on it")
	r := run.Run{ID: "issue-12", Kind: run.KindIssue, Issue: 12, Ref: "main", Base: "main", Branch: "gardener/issue-12",
		Settings: config.Settings{Agent: "claude", MaxRounds: 1}, Thread: 12, Ack: ack.ID, Title: "Crash"}
	_, result := w.agent(t, r, editScript)
	w.publish(t, r, result)
	if len(w.gh.PRs) != 1 || !strings.HasPrefix(w.gh.PRs[0].Body, "Closes #12") || w.gh.PRs[0].Title != "Add main (#12)" {
		t.Fatalf("PR %+v", w.gh.PRs)
	}
	if body := w.gh.CommentsOn[12][0].Body; !strings.Contains(body, "I opened #") {
		t.Fatalf("answer %q", body)
	}
}

func TestReply(t *testing.T) {
	w := newWorld(t)
	// The gardener's branch, with one commit.
	git(t, w.checkout, "checkout", "--quiet", "-b", "gardener/deps")
	os.WriteFile(filepath.Join(w.checkout, "a.txt"), []byte("a\n"), 0o644)
	git(t, w.checkout, "add", "-A")
	git(t, w.checkout, "commit", "--quiet", "-m", "first")
	git(t, w.checkout, "push", "--quiet", "origin", "gardener/deps")
	head := git(t, w.checkout, "rev-parse", "HEAD")
	ack, _ := w.gh.CreateComment(context.Background(), 20, "Working on it")
	r := run.Run{ID: "reply-20-5", Kind: run.KindReply, Task: "deps", PR: 20, Ref: "gardener/deps", HeadSHA: head, Base: "main",
		Branch: "gardener/deps", Settings: config.Settings{Agent: "claude", MaxRounds: 1}, Sender: "writer", Thread: 20, Ack: ack.ID, Request: "rename it"}

	status, result := w.agent(t, r, `echo b > "$CODE/a.txt"; printf 'Renamed.' > "$OUT/summary.md"`)
	if status.Base != head {
		t.Fatalf("base %s, head %s", status.Base, head)
	}
	if outcome := w.publish(t, r, result); outcome.Failed {
		t.Fatalf("%+v", outcome)
	}
	if got := git(t, w.publishCheckout, "log", "--format=%s", "-1", "origin/gardener/deps"); got != "Follow-up for @writer" {
		t.Fatalf("commit %q", got)
	}
	if body := w.gh.CommentsOn[20][0].Body; !strings.Contains(body, "Renamed.") || !strings.Contains(body, "I pushed") {
		t.Fatalf("answer %q", body)
	}

	// Someone pushes while the next run works: it must not push over them.
	git(t, w.checkout, "fetch", "--quiet", "origin")
	git(t, w.checkout, "reset", "--quiet", "--hard", "origin/gardener/deps")
	head = git(t, w.checkout, "rev-parse", "HEAD")
	r.HeadSHA, r.ID = head, "reply-20-6"
	_, result = w.agent(t, r, `echo c > "$CODE/a.txt"`)
	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "--quiet", "-b", "gardener/deps", w.origin, other)
	os.WriteFile(filepath.Join(other, "b.txt"), []byte("person\n"), 0o644)
	git(t, other, "add", "-A")
	git(t, other, "commit", "--quiet", "-m", "by a person")
	git(t, other, "push", "--quiet", "origin", "gardener/deps")
	outcome := w.publish(t, r, result)
	if !outcome.Failed || !strings.Contains(outcome.Message, "the branch moved") {
		t.Fatalf("%+v", outcome)
	}
	if got := git(t, w.publishCheckout, "ls-remote", "origin", "refs/heads/gardener/deps"); !strings.HasPrefix(got, git(t, other, "rev-parse", "HEAD")) {
		t.Fatal("the person's commit was overwritten")
	}
}

func TestCheckSkipsKnownTargets(t *testing.T) {
	w := newWorld(t)
	r := taskRun()
	r.Check, r.Target, r.Declined = "echo checking >&2; echo 1.2.0", "1.2.0", []string{"1.1.0"}
	status, _ := w.agent(t, r, editScript)
	if !status.Skipped || !strings.Contains(status.Reason, "already proposes 1.2.0") {
		t.Fatalf("%+v", status)
	}
	r.Check = "echo 1.1.0"
	if status, _ := w.agent(t, r, editScript); !status.Skipped || !strings.Contains(status.Reason, "declined") {
		t.Fatalf("%+v", status)
	}
	r.Check = "true"
	if status, _ := w.agent(t, r, editScript); !status.Skipped {
		t.Fatalf("empty output: %+v", status)
	}
	r.Check = "echo 1.3.0"
	r.Title = "update to {{target}}"
	status, result := w.agent(t, r, editScript)
	if status.Skipped || status.Target != "1.3.0" {
		t.Fatalf("%+v", status)
	}
	w.publish(t, r, result)
	if len(w.gh.PRs) != 1 || w.gh.PRs[0].Title != "update to 1.3.0" {
		t.Fatalf("PR %+v", w.gh.PRs)
	}
	if m, _ := marker.Find(w.gh.PRs[0].Body); m.Target != "1.3.0" {
		t.Fatalf("marker %+v", m)
	}
}
