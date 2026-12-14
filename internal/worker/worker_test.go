package worker_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/agentrun"
	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/fakegh"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
	"github.com/lutrarutra/codeflower-gardener/internal/publish"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
	"github.com/lutrarutra/codeflower-gardener/internal/worker"
)

// Runs end to end, with real git, a bare origin and a fake codeflower that
// records its arguments, keeps a task folder as codeflower does and changes
// the clone the way an agent would.

const repo = "owner/repo"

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

type world struct {
	t        *testing.T
	root     string
	origin   string
	project  string
	calls    string
	sentinel string
	gh       *fakegh.GitHub
	store    *chats.Store
	worker   *worker.Worker
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{
		t: t, root: root, origin: filepath.Join(root, "origin.git"), project: filepath.Join(root, "projects", "gardener-owner-repo"),
		calls: filepath.Join(root, "calls"), sentinel: filepath.Join(root, "hostile-code-ran"), gh: fakegh.New(),
		store: &chats.Store{Root: filepath.Join(root, "state")},
	}
	git(t, root, "init", "--quiet", "--bare", "-b", "main", w.origin)
	seed := filepath.Join(root, "seed")
	git(t, root, "init", "--quiet", "-b", "main", seed)
	os.MkdirAll(filepath.Join(seed, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(seed, "main.go"), []byte("package main\n"), 0o644)
	os.WriteFile(filepath.Join(seed, ".github", "workflows", "ci.yml"), []byte("on: push\n"), 0o644)
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "--quiet", "-m", "init")
	git(t, seed, "push", "--quiet", w.origin, "main")
	w.worker = &worker.Worker{
		Store:       w.store,
		Runner:      &agentrun.Runner{Secrets: func(name string) string { return map[string]string{"ANTHROPIC_API_KEY": "key"}[name] }},
		GitHub:      func(string) worker.API { return w.gh },
		Remote:      func(string) string { return w.origin },
		Project:     func(string) string { return w.project },
		ProjectName: func(string) string { return "gardener-owner-repo" },
		Bot:         w.gh.Bot.Login, BotID: w.gh.Bot.ID,
		Now: func() time.Time { return w.gh.Now },
	}
	w.agent("", "")
	return w
}

// agent installs the fake codeflower: early runs before the task exists (a
// start that fails there leaves no session), script once it does, with the
// clone as $CODE, the output folder as $OUT and the task folder as $TASK.
func (w *world) agent(early, script string) {
	w.t.Helper()
	path := filepath.Join(w.root, "codeflower")
	text := `#!/bin/sh
{ echo ---; printf '%s\n' "$@"; } >> ` + w.calls + `
while [ $# -gt 0 ]; do
  case "$1" in
    --continue) TASK="$2"; shift ;;
    --state) STATE="$2"; shift ;;
    --code) CODE="$2"; shift ;;
    --output) OUT="$2"; shift ;;
    --prompt) PROMPT="$2"; shift ;;
  esac
  shift
done
test -n "$CODEFLOWER_CONFIG" || exit 9
SENTINEL=` + w.sentinel + `
` + early + `
if [ -n "$TASK" ]; then
  CODE=$(cat "$TASK/code"); OUT=$(cat "$TASK/out")
else
  TASK="$STATE/tasks/$(date +%s%N)"
  mkdir -p "$TASK"
  echo "$CODE" > "$TASK/code"; echo "$OUT" > "$TASK/out"
  printf '{"mounts":[{"source":"%s"},{"source":"%s"}]}' "$CODE" "$OUT" > "$TASK/task.json"
fi
N=$(( $(ls "$TASK/attempts" 2>/dev/null | wc -l) + 1 ))
mkdir -p "$TASK/attempts/$N"
if [ -n "$PROMPT" ]; then cp "$PROMPT" "$TASK/attempts/$N/prompt.md"; fi
printf '{"status":"done","message":"","usage":{"totals":{"tokens":{"totalTokens":12000}}}}' > "$TASK/attempts/$N/result.json"
` + script + "\n"
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.worker.Runner.Codeflower = path
}

// lastCall is the latest codeflower command line.
func (w *world) lastCall() []string {
	w.t.Helper()
	data, err := os.ReadFile(w.calls)
	if err != nil {
		w.t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(data)), "---\n")
	return strings.Split(strings.TrimSpace(calls[len(calls)-1]), "\n")
}

func (w *world) do(r run.Run) publish.Outcome {
	w.t.Helper()
	outcome, err := w.worker.Do(context.Background(), r, false)
	if err != nil {
		w.t.Fatalf("Do: %v", err)
	}
	return outcome
}

func (w *world) chat(id string) *chats.Chat {
	w.t.Helper()
	chat, err := w.store.Get(repo, id)
	if err != nil {
		w.t.Fatalf("chat %s: %v", id, err)
	}
	return chat
}

func (w *world) clone(branch string) string {
	w.t.Helper()
	directory := filepath.Join(w.t.TempDir(), "clone")
	git(w.t, w.root, "clone", "--quiet", "-b", branch, w.origin, directory)
	return directory
}

func (w *world) person(number int, body string) {
	w.CommentsOn(number, github.Comment{ID: time.Now().UnixNano(), Body: body, User: github.User{Login: "writer", Type: "User"}, CreatedAt: w.gh.Now})
}

func (w *world) CommentsOn(number int, comment github.Comment) {
	w.gh.CommentsOn[number] = append(w.gh.CommentsOn[number], comment)
}

func (w *world) later(d time.Duration) { w.gh.Now = w.gh.Now.Add(d) }

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// hostile is an agent that also plants code in its clone's .git that would
// run on the gardener's machine if the gardener used that git directory.
const hostile = `
printf '#!/bin/sh\ntouch %s\n' "$SENTINEL" > "$CODE/.git/hooks/pre-commit"
cp "$CODE/.git/hooks/pre-commit" "$CODE/.git/hooks/post-checkout"
chmod +x "$CODE/.git/hooks/pre-commit" "$CODE/.git/hooks/post-checkout"
git --git-dir="$CODE/.git" config core.fsmonitor "$CODE/.git/hooks/pre-commit"
git --git-dir="$CODE/.git" config core.hooksPath "$CODE/.git/hooks"
`

const fix = `
echo 'func main() {}' >> "$CODE/main.go"
printf 'Fixed the crash.\n' > "$OUT/summary.md"
printf '{"title": "Fix the crash"}' > "$OUT/result.json"
`

func issueRun(w *world) run.Run {
	ack, _ := w.gh.CreateComment(context.Background(), 12, "Working on it"+marker.Encode(marker.Marker{Kind: "ack", Run: "issue-12-1", Chat: "issue-12"}))
	return run.Run{ID: "issue-12-1", Repo: repo, Kind: run.KindIssue, Chat: "issue-12", Issue: 12, Base: "main", Ref: "main", Branch: "gardener/issue-12",
		Settings: config.Settings{Agent: "claude", Model: "opus", MaxRounds: 2}, Title: "Crash", Thread: 12, Ack: ack.ID,
		Senders: []string{"maintainer"}, Files: map[string]string{"issue.md": "# Crash\n\nIt crashes."}}
}

func TestIssueChatOpensAPRAndAMentionContinuesIt(t *testing.T) {
	w := newWorld(t)
	w.agent("", `test -f "$(dirname "$OUT")/context/issue.md" || exit 7`+hostile+fix)
	outcome := w.do(issueRun(w))
	if outcome.Failed || len(w.gh.PRs) != 1 {
		t.Fatalf("outcome %+v", outcome)
	}
	pr := w.gh.PRs[0]
	if !strings.HasPrefix(pr.Body, "Closes #12") || pr.Title != "Fix the crash (#12)" || pr.Head.Ref != "gardener/issue-12" {
		t.Fatalf("PR %+v", pr)
	}
	if m, _ := marker.Find(pr.Body); m.Chat != "issue-12" || m.Kind != run.KindIssue || m.Issue != 12 {
		t.Fatalf("marker %+v", m)
	}
	if !strings.Contains(pr.Body, "chat `issue-12` in project `gardener-owner-repo`") || !strings.Contains(pr.Body, "12k tokens") {
		t.Fatalf("footer: %s", pr.Body)
	}
	if answer := w.gh.BotComments(12)[0]; !strings.Contains(answer, "I opened #") {
		t.Fatalf("answer %q", answer)
	}
	args := w.lastCall()
	if args[0] != "task" || !contains(args, "--state") || !contains(args, w.project) || contains(args, "--isolate-network") || !contains(args, "--skip-report") {
		t.Fatalf("start args %v", args)
	}
	chat := w.chat("issue-12")
	head := git(t, w.root, "--git-dir="+w.origin, "rev-parse", "gardener/issue-12")
	if chat.TaskFolder == "" || !strings.HasPrefix(chat.TaskFolder, w.project) || chat.PR != pr.Number || chat.Head != head || chat.Attempts != 1 || chat.Running != nil {
		t.Fatalf("chat %+v (head %s)", chat, head)
	}
	if author := git(t, w.root, "--git-dir="+w.origin, "log", "-1", "--format=%an <%ae>", "gardener/issue-12"); author != "my-gardener[bot] <42+my-gardener[bot]@users.noreply.github.com>" {
		t.Fatalf("author %q", author)
	}

	// A person pushes a commit and asks for more on the pull request.
	w.later(time.Hour)
	person := w.clone("gardener/issue-12")
	os.WriteFile(filepath.Join(person, "notes.txt"), []byte("by a person\n"), 0o644)
	git(t, person, "add", "-A")
	git(t, person, "commit", "--quiet", "-m", "Add notes")
	git(t, person, "push", "--quiet", "origin", "gardener/issue-12")
	w.person(pr.Number, "@codeflower-gardener also handle nil")
	w.later(time.Hour)

	w.agent("", hostile+`
test -f "$CODE/notes.txt" || exit 7
echo 'func nilSafe() {}' >> "$CODE/main.go"
printf 'Handled nil.\n' > "$OUT/summary.md"
printf '{"title": "Handle nil"}' > "$OUT/result.json"
`)
	ack, _ := w.gh.CreateComment(context.Background(), pr.Number, "Continuing the chat")
	followup := run.Run{ID: "issue-12-2", Repo: repo, Kind: run.KindFollowUp, Chat: "issue-12", Issue: 12, PR: pr.Number, Base: "main",
		Ref: "gardener/issue-12", Branch: "gardener/issue-12", Settings: config.Settings{Agent: "claude", Model: "opus", MaxRounds: 1},
		Thread: pr.Number, Ack: ack.ID, Senders: []string{"writer"}}
	if outcome := w.do(followup); outcome.Failed {
		t.Fatalf("follow-up %+v", outcome)
	}
	args = w.lastCall()
	if args[0] != "task" || args[1] != "--continue" || args[2] != chat.TaskFolder || contains(args, "--state") || contains(args, "--code") || contains(args, "--isolate-network") {
		t.Fatalf("continue args %v", args)
	}
	prompt, err := os.ReadFile(filepath.Join(chat.TaskFolder, "attempts", "2", "prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "also handle nil") || !strings.Contains(string(prompt), "Add notes") || strings.Contains(string(prompt), "Working on it") {
		t.Fatalf("follow-up prompt:\n%s", prompt)
	}
	if log := git(t, w.root, "--git-dir="+w.origin, "log", "--format=%s", "main..gardener/issue-12"); log != "Handle nil\nAdd notes\nFix the crash (#12)" {
		t.Fatalf("branch %q", log)
	}
	if body := w.gh.BotComments(pr.Number)[0]; !strings.Contains(body, "I pushed") || !strings.Contains(body, "Handled nil.") {
		t.Fatalf("answer %q", body)
	}
	if chat := w.chat("issue-12"); chat.Attempts != 2 || chat.Since != w.gh.Now {
		t.Fatalf("chat %+v", chat)
	}
	if _, err := os.Stat(w.sentinel); err == nil {
		t.Fatal("code the agent planted in its clone's .git ran on the gardener's machine")
	}
}

func taskRun() run.Run {
	return run.Run{ID: "task-deps-1", Repo: repo, Kind: run.KindTask, Chat: "task-deps-20261212-1023", Task: "deps", Base: "main", Ref: "main",
		Branch: "gardener/deps", Settings: config.Settings{Agent: "claude", MaxRounds: 1}, Output: "pull-request", Source: "Update."}
}

func TestIsolationOnlyWhenAsked(t *testing.T) {
	w := newWorld(t)
	w.agent("", fix)
	r := taskRun()
	on := true
	r.Settings.IsolateNetwork, r.Settings.Network = &on, []string{"registry.example.org"}
	w.do(r)
	args := w.lastCall()
	if !contains(args, "--isolate-network") || !contains(args, "--allowlist") {
		t.Fatalf("start args %v", args)
	}
}

func TestWorkflowChangesAreRefused(t *testing.T) {
	w := newWorld(t)
	w.agent("", `echo 'on: pull_request_target' > "$CODE/.github/workflows/ci.yml"`)
	outcome := w.do(taskRun())
	if !outcome.Failed || !strings.Contains(outcome.Message, ".github/workflows/ci.yml") || len(w.gh.PRs) != 0 {
		t.Fatalf("%+v", outcome)
	}
	if out := git(t, w.root, "--git-dir="+w.origin, "branch", "--list"); strings.Contains(out, "gardener/deps") {
		t.Fatal("pushed")
	}
}

func TestOnlyGardenerBranchesArePushed(t *testing.T) {
	w := newWorld(t)
	w.agent("", fix)
	r := taskRun()
	r.Branch = "main"
	before := git(t, w.root, "--git-dir="+w.origin, "rev-parse", "main")
	outcome := w.do(r)
	if !outcome.Failed || !strings.Contains(outcome.Message, "gardener/") {
		t.Fatalf("%+v", outcome)
	}
	if after := git(t, w.root, "--git-dir="+w.origin, "rev-parse", "main"); after != before {
		t.Fatal("main moved")
	}
}

func TestNestedRepositoriesAreRefused(t *testing.T) {
	w := newWorld(t)
	w.agent("", `mkdir -p "$CODE/vendor/x" && git init --quiet "$CODE/vendor/x" && echo y > "$CODE/vendor/x/y"`)
	if outcome := w.do(taskRun()); !outcome.Failed || !strings.Contains(outcome.Message, "vendor/x/.git") {
		t.Fatalf("%+v", outcome)
	}
}

func TestTaskWithoutChangesOpensNothing(t *testing.T) {
	w := newWorld(t)
	w.agent("", `printf 'All up to date.' > "$OUT/summary.md"`)
	outcome := w.do(taskRun())
	if outcome.Failed || len(w.gh.PRs) != 0 || !strings.Contains(outcome.Message, "All up to date.") {
		t.Fatalf("%+v", outcome)
	}
	if chat := w.chat("task-deps-20261212-1023"); chat.TaskFolder == "" || chat.Attempts != 1 {
		t.Fatalf("the chat stays, to be read: %+v", chat)
	}
}

func TestCheckSkipsKnownTargets(t *testing.T) {
	w := newWorld(t)
	w.agent("", fix)
	output := "1.2.0"
	w.worker.Runner.RunCheck = func(_ context.Context, directory, command string, _ io.Writer) (string, error) {
		if _, err := os.Stat(filepath.Join(directory, "main.go")); err != nil {
			t.Fatalf("the check runs on the clone: %v", err)
		}
		return "checking\n" + output + "\n", nil
	}
	r := taskRun()
	r.Check, r.Target, r.Title = "./latest", "1.2.0", "update to {{target}}"
	if outcome := w.do(r); outcome.Failed || !strings.Contains(outcome.Message, "already proposes 1.2.0") {
		t.Fatalf("%+v", outcome)
	}
	if _, err := os.Stat(w.calls); err == nil {
		t.Fatal("the agent ran for a skipped task")
	}
	output = "1.3.0"
	if outcome := w.do(r); outcome.Failed || len(w.gh.PRs) != 1 || w.gh.PRs[0].Title != "update to 1.3.0" {
		t.Fatalf("%+v", outcome)
	}
	if m, _ := marker.Find(w.gh.PRs[0].Body); m.Target != "1.3.0" || m.Chat != r.Chat {
		t.Fatalf("marker %+v", m)
	}
}

func TestBranchMovedDuringAFollowUp(t *testing.T) {
	w := newWorld(t)
	w.agent("", fix)
	w.do(taskRun())
	pr := w.gh.PRs[0]
	other := w.clone("gardener/deps")
	// Someone pushes while the agent works.
	w.agent("", `echo c > "$CODE/c.txt"
cd `+other+` && echo person > person.txt && git add -A && git -c user.name=p -c user.email=p@p commit --quiet -m person && git push --quiet origin gardener/deps`)
	w.later(time.Hour)
	r := run.Run{ID: "task-deps-2", Repo: repo, Kind: run.KindFollowUp, Chat: "task-deps-20261212-1023", Task: "deps", PR: pr.Number, Base: "main",
		Ref: "gardener/deps", Branch: "gardener/deps", Settings: config.Settings{Agent: "claude", MaxRounds: 1}, Thread: pr.Number, Senders: []string{"writer"}}
	outcome := w.do(r)
	if !outcome.Failed || !strings.Contains(outcome.Message, "the branch moved") {
		t.Fatalf("%+v", outcome)
	}
	if got := git(t, w.root, "--git-dir="+w.origin, "log", "-1", "--format=%s", "gardener/deps"); got != "person" {
		t.Fatalf("the person's commit was overwritten: %q", got)
	}
}

func TestAStartThatFailsKeepsNoChat(t *testing.T) {
	w := newWorld(t)
	w.agent(`echo "Starting a code flower task" >&2; echo "codeflower: network isolation needs Linux" >&2; echo "a later line" >&2; exit 1`, "")
	r := issueRun(w)
	outcome := w.do(r)
	if !outcome.Failed || !strings.Contains(w.gh.BotComments(12)[0], "codeflower task failed (exit 1): network isolation needs Linux") {
		t.Fatalf("%+v / %v", outcome, w.gh.BotComments(12))
	}
	if w.store.Has(repo, "issue-12") {
		t.Fatal("a chat whose session never started was kept")
	}
	kept, err := os.ReadFile(filepath.Join(w.store.Root, "repos", "owner", "repo", "failed", r.ID+".log"))
	if err != nil || !strings.Contains(string(kept), "network isolation needs Linux") {
		t.Fatalf("the failed start's log: %v\n%s", err, kept)
	}
}

func TestAFollowUpOfAMissingChatSaysSo(t *testing.T) {
	w := newWorld(t)
	r := run.Run{ID: "x", Repo: repo, Kind: run.KindFollowUp, Chat: "pr-20", PR: 20, Base: "main", Ref: "gardener/deps", Branch: "gardener/deps",
		Settings: config.Settings{Agent: "claude"}, Thread: 20}
	if outcome := w.do(r); !outcome.Failed || !strings.Contains(w.gh.BotComments(20)[0], "gone") {
		t.Fatalf("%+v", outcome)
	}
}

func TestAnOpenWindowHoldsTheChat(t *testing.T) {
	w := newWorld(t)
	w.agent("", fix)
	w.do(taskRun())
	pr := w.gh.PRs[0]
	w.agent(`if [ -n "$TASK" ]; then printf '{"status":"failed","message":"the session is open on another worker"}' > "$TASK/attempts/1/result.json"; exit 1; fi`, "")
	w.later(time.Hour)
	r := run.Run{ID: "task-deps-2", Repo: repo, Kind: run.KindFollowUp, Chat: "task-deps-20261212-1023", Task: "deps", PR: pr.Number, Base: "main",
		Ref: "gardener/deps", Branch: "gardener/deps", Settings: config.Settings{Agent: "claude", MaxRounds: 1}, Thread: pr.Number, Senders: []string{"writer"}}
	if outcome := w.do(r); !outcome.Failed || !strings.Contains(outcome.Message, "open in a window") {
		t.Fatalf("%+v", outcome)
	}
	if chat := w.chat("task-deps-20261212-1023"); chat.TaskFolder == "" {
		t.Fatal("the chat must stay")
	}
}

func TestStoppingKeepsTheRun(t *testing.T) {
	w := newWorld(t)
	// Interrupt only once the agent sleeps: bash, /bin/sh on macOS, goes on
	// with a script after an interrupt that reached it while it waited on a
	// command that exited normally, so an earlier interrupt would be lost.
	// The marker is written by the shell itself, not by a command (touch),
	// for the same reason.
	w.agent("", `: > "$TASK/attempts/$N/sleeping"; exec sleep 30`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 200 {
			if found, _ := filepath.Glob(filepath.Join(w.project, "tasks", "*", "attempts", "1", "sleeping")); len(found) > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	r := issueRun(w)
	started := time.Now()
	_, err := w.worker.Do(ctx, r, false)
	if !errors.Is(err, worker.ErrInterrupted) || time.Since(started) > 20*time.Second {
		t.Fatalf("Do: %v after %s", err, time.Since(started))
	}
	chat := w.chat("issue-12")
	if chat.Running == nil || chat.Running.ID != r.ID || chat.TaskFolder == "" {
		t.Fatalf("chat %+v", chat)
	}
	if len(w.gh.BotComments(12)) != 1 || !strings.Contains(w.gh.BotComments(12)[0], "Working on it") {
		t.Fatalf("nothing is said when stopping: %v", w.gh.BotComments(12))
	}

	// The next start goes on with the session, without a new prompt.
	w.agent("", fix)
	if _, err := w.worker.Do(context.Background(), *chat.Running, true); err != nil {
		t.Fatal(err)
	}
	args := w.lastCall()
	if args[1] != "--continue" || contains(args, "--prompt") {
		t.Fatalf("resume args %v", args)
	}
	if len(w.gh.PRs) != 1 || w.chat("issue-12").Running != nil {
		t.Fatalf("PRs %v", w.gh.PRs)
	}
}

// The chat record is plain JSON, readable by people.
// TestStoppingEscalates: an agent that does not end on the interrupt (a long
// wrap-up) gets SIGTERM after WrapUp, so codeflower stops its sandbox rather
// than being killed.
func TestStoppingEscalates(t *testing.T) {
	w := newWorld(t)
	w.worker.Runner.WrapUp, w.worker.Runner.StopWait = 500*time.Millisecond, 5*time.Second
	terminated := filepath.Join(w.root, "terminated")
	w.agent("", `trap '' INT; trap 'touch `+terminated+`; exit 143' TERM; touch "$TASK/attempts/$N/sleeping"; while :; do sleep 0.1; done`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 200 {
			if found, _ := filepath.Glob(filepath.Join(w.project, "tasks", "*", "attempts", "1", "sleeping")); len(found) > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	started := time.Now()
	_, err := w.worker.Do(ctx, issueRun(w), false)
	if !errors.Is(err, worker.ErrInterrupted) || time.Since(started) > 4*time.Second {
		t.Fatalf("Do: %v after %s", err, time.Since(started))
	}
	if _, err := os.Stat(terminated); err != nil {
		t.Fatal("the agent was not sent SIGTERM")
	}
}

func TestChatRecord(t *testing.T) {
	w := newWorld(t)
	w.agent("", fix)
	w.do(taskRun())
	directory, _ := w.store.Directory(repo, "task-deps-20261212-1023")
	data, err := os.ReadFile(filepath.Join(directory, "chat.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil || record["branch"] != "gardener/deps" {
		t.Fatalf("%v: %s", err, data)
	}
}
