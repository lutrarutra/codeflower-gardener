// Package worker carries out one run of a chat: it brings the chat's clone to
// the commit the agent starts from, runs a task's check, starts or continues
// the agent's session, collects what it changed with the gardener's own git
// directory, and publishes the result. It keeps the chat's record, so that a
// later comment continues the same session.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/access"
	"github.com/lutrarutra/codeflower-gardener/internal/agentrun"
	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/prompt"
	"github.com/lutrarutra/codeflower-gardener/internal/publish"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
	"github.com/lutrarutra/codeflower-gardener/internal/workspace"
)

// API is what a run needs from GitHub: publishing, and reading what was said
// since the chat's last run.
type API interface {
	publish.API
	Permission(ctx context.Context, login string) (string, error)
	Comments(ctx context.Context, number int) ([]github.Comment, error)
	Reviews(ctx context.Context, number int) ([]github.Review, error)
	ReviewComments(ctx context.Context, number int) ([]github.ReviewComment, error)
}

// ErrInterrupted is Do's answer when the gardener stops during a run: the
// chat keeps the run, which the next start continues.
var ErrInterrupted = errors.New("interrupted: the gardener is stopping")

// Worker runs chats.
type Worker struct {
	Store  *chats.Store
	Runner *agentrun.Runner
	// GitHub is a repository's API client.
	GitHub func(repo string) API
	// Remote is a repository's git URL, and Token the token git fetches and
	// pushes with (nil for none).
	Remote func(repo string) string
	Token  func(ctx context.Context, repo string) (string, error)
	// Project is a repository's code flower project folder, ProjectName its
	// name.
	Project     func(repo string) string
	ProjectName func(repo string) string
	// Bot is the gardener's login and BotID its user id.
	Bot   string
	BotID int64
	// Web is GitHub's site, for links.
	Web string
	Now func() time.Time
	Log io.Writer
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) logf(format string, args ...any) {
	if w.Log != nil {
		fmt.Fprintf(w.Log, format+"\n", args...)
	}
}

// Do carries out a run. resume is set when a gardener that stopped during
// the run starts again: a chat whose session started goes on from where it
// was interrupted.
func (w *Worker) Do(ctx context.Context, r run.Run, resume bool) (publish.Outcome, error) {
	folders, err := w.Store.Folders(r.Repo, r.Chat)
	if err != nil {
		return publish.Outcome{}, err
	}
	gh := w.GitHub(r.Repo)
	ws := &workspace.Workspace{Folders: folders, Remote: w.Remote(r.Repo)}
	if w.Token != nil {
		ws.Token = func(ctx context.Context) (string, error) { return w.Token(ctx, r.Repo) }
	}
	publisher := &publish.Publisher{API: gh, Git: ws, Bot: w.Bot, BotID: w.BotID, Web: w.Web, Log: w.Log}
	if w.ProjectName != nil {
		publisher.Project = w.ProjectName(r.Repo)
	}

	chat, err := w.Store.Get(r.Repo, r.Chat)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if r.Kind == run.KindFollowUp {
			return w.fail(ctx, publisher, r, "this conversation's chat is gone from the gardener's machine. Mention me again to start a new one")
		}
		chat = &chats.Chat{
			ID: r.Chat, Repo: r.Repo, Kind: r.Kind, Task: r.Task, Issue: r.Issue, PR: r.PR, Branch: r.Branch,
			Agent: r.Settings.Agent, Model: r.Settings.Model, Effort: r.Settings.Effort, Created: w.now(),
		}
	case err != nil:
		return publish.Outcome{}, err
	}
	// A second request for a chat that started meanwhile continues it.
	if !resume && r.Kind != run.KindFollowUp && chat.TaskFolder != "" {
		r.Kind = run.KindFollowUp
	}
	if r.Kind == run.KindFollowUp && chat.TaskFolder == "" && !(resume && chat.Running != nil) {
		_ = w.Store.Delete(r.Repo, r.Chat)
		return w.fail(ctx, publisher, r, "this conversation's chat never started. Mention me again to start a new one")
	}
	chat.Running = &r
	if err := w.Store.Save(chat); err != nil {
		return publish.Outcome{}, err
	}

	log, err := os.OpenFile(folders.Log(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return publish.Outcome{}, err
	}
	defer log.Close()
	started := w.now()
	fmt.Fprintf(log, "\n=== %s run %s (%s) at %s\n", r.Kind, r.ID, strings.Join(r.Senders, ", "), started.UTC().Format(time.RFC3339))

	outcome, err := w.attempt(ctx, chat, folders, ws, publisher, gh, r, resume, started, log)
	if ctx.Err() != nil {
		// Stopping: nothing is said on GitHub, and the chat keeps the run
		// (and its task folder, when the session started) for the next
		// start.
		fmt.Fprintf(log, "=== interrupted: the gardener is stopping\n")
		return publish.Outcome{}, ErrInterrupted
	}
	if err != nil {
		fmt.Fprintf(log, "error: %v\n", err)
		w.logf("%s %s: %v", r.Repo, r.Chat, err)
		outcome, err = w.fail(ctx, publisher, r, err.Error())
	}
	fmt.Fprintf(log, "=== %s\n", outcome.Message)

	// A chat whose session never started is not kept: the next request
	// starts it again. Its log is, to show why.
	if chat.TaskFolder == "" {
		if kept, deleteErr := w.Store.DeleteKeepingLog(r.Repo, r.Chat, r.ID); kept != "" {
			w.logf("%s %s: the run never started a session; its log is %s", r.Repo, r.Chat, kept)
		} else if deleteErr != nil {
			w.logf("%s %s: removing the chat: %v", r.Repo, r.Chat, deleteErr)
		}
		return outcome, err
	}
	chat.Running = nil
	chat.Since = started
	chat.Attempts++
	if outcome.PR != 0 {
		chat.PR = outcome.PR
	}
	if outcome.Head != "" {
		chat.Head = outcome.Head
	}
	if saveErr := w.Store.Save(chat); saveErr != nil && err == nil {
		err = saveErr
	}
	return outcome, err
}

// attempt does the run's work; an error is reported on the thread by Do.
func (w *Worker) attempt(ctx context.Context, chat *chats.Chat, folders chats.Folders, ws *workspace.Workspace, publisher *publish.Publisher,
	gh API, r run.Run, resume bool, started time.Time, log io.Writer) (publish.Outcome, error) {
	branches := []string{r.Base}
	if r.Ref != r.Base {
		branches = append(branches, r.Ref)
	}
	heads, err := ws.Fetch(ctx, branches...)
	if err != nil {
		return publish.Outcome{}, fmt.Errorf("fetching %s: %w", strings.Join(branches, ", "), err)
	}
	start := heads[r.Ref]
	var moved string
	if r.Kind == run.KindFollowUp && r.PR != 0 {
		moved = ws.Commits(ctx, chat.Head, start)
	}
	if err := ws.Prepare(ctx, start, r.Branch); err != nil {
		return publish.Outcome{}, fmt.Errorf("preparing the clone: %w", err)
	}
	resultDir := filepath.Join(folders.Work(), "result")
	if err := os.RemoveAll(resultDir); err != nil {
		return publish.Outcome{}, err
	}
	if err := os.MkdirAll(resultDir, 0o700); err != nil {
		return publish.Outcome{}, err
	}

	status := agentrun.Status{Base: start}
	if r.Kind == run.KindTask && !resume {
		check, err := w.Runner.Check(ctx, r, folders, log)
		if err != nil {
			return publish.Outcome{}, err
		}
		status.Target = check.Target
		if check.Skip {
			status.Skipped, status.Reason = true, check.Reason
			if err := agentrun.WriteJSON(filepath.Join(resultDir, agentrun.StatusFile), status); err != nil {
				return publish.Outcome{}, err
			}
			return publisher.Publish(ctx, r, resultDir)
		}
	}

	text, err := w.compose(ctx, gh, chat, folders, r, status.Target, moved, resume)
	if err != nil {
		return publish.Outcome{}, err
	}
	attempt := agentrun.Attempt{Run: r, Folders: folders, Project: w.Project(r.Repo), TaskFolder: chat.TaskFolder, Prompt: text}
	if resume && chat.TaskFolder != "" && r.Kind != run.KindFollowUp {
		attempt.Prompt = "" // the interrupted first run goes on
	}
	outcome, err := w.Runner.Agent(ctx, attempt, resultDir, log)
	if outcome.TaskFolder != "" && outcome.TaskFolder != chat.TaskFolder {
		chat.TaskFolder = outcome.TaskFolder
		_ = w.Store.Save(chat)
	}
	if err != nil {
		return publish.Outcome{}, err
	}
	if ctx.Err() != nil {
		// Stopping: Do keeps the run for the next start, and nothing is
		// published.
		return publish.Outcome{}, ctx.Err()
	}
	status.Exit, status.Message = outcome.Exit, outcome.Result.Message
	if outcome.Exit == 0 || outcome.Exit == 2 {
		changes, err := ws.Collect(ctx, start)
		if err != nil {
			status.Refused = err.Error()
		} else {
			status.Changed, status.Files = len(strings.TrimSpace(string(changes.Patch))) > 0, changes.Files
			if err := os.WriteFile(filepath.Join(resultDir, agentrun.PatchFile), changes.Patch, 0o600); err != nil {
				return publish.Outcome{}, err
			}
		}
	}
	if err := agentrun.WriteJSON(filepath.Join(resultDir, agentrun.StatusFile), status); err != nil {
		return publish.Outcome{}, err
	}
	return publisher.Publish(ctx, r, resultDir)
}

// compose writes the run's context files and composes its prompt.
func (w *Worker) compose(ctx context.Context, gh API, chat *chats.Chat, folders chats.Folders, r run.Run, target, moved string, resume bool) (string, error) {
	data := prompt.Data{
		Repo:     "/data/code/" + folders.Name,
		Output:   "/data/output/" + prompt.OutputFolder,
		Context:  "/data/input/" + prompt.ContextFolder,
		Checkout: r.Ref, Base: r.Base, Setup: r.Settings.Setup,
		Sender: r.Sender(), Request: r.Request,
	}
	if r.Kind != run.KindFollowUp && !(resume && chat.TaskFolder != "") {
		// A new chat: its files, and nothing from an earlier one.
		if err := os.RemoveAll(folders.Context()); err != nil {
			return "", err
		}
		files := map[string]string{"README.md": fmt.Sprintf("Context for the gardener's chat %s.\n", r.Chat)}
		for name, text := range r.Files {
			files[name] = text
		}
		if err := prompt.WriteFiles(folders.Context(), files); err != nil {
			return "", err
		}
	}
	switch r.Kind {
	case run.KindTask:
		data.Task, data.TaskPrompt, data.Target = r.Task, r.Source, target
	case run.KindIssue:
		data.Issue, data.IssueTitle, data.Extra = r.Issue, r.Title, r.Source
	case run.KindReply:
		data.PR = r.PR
		_, data.HasTask = r.Files["task.md"]
		_, data.HasIssue = r.Files["issue.md"]
	case run.KindFollowUp:
		data.PR, data.Issue, data.Moved = r.PR, r.Issue, moved
		entries, err := w.newEntries(ctx, gh, chat, r)
		if err != nil {
			return "", err
		}
		if len(entries) <= prompt.MaxInline {
			data.Entries = entries
		} else {
			name := fmt.Sprintf("followups/%d.md", chat.Attempts+1)
			if err := prompt.WriteFiles(folders.Context(), map[string]string{name: entries}); err != nil {
				return "", err
			}
			data.EntriesFile = name
		}
	}
	return prompt.Compose(r.Kind, data)
}

// newEntries renders what people said on the run's pull request and issue
// since the chat's last run, without the gardener's own comments.
func (w *Worker) newEntries(ctx context.Context, gh API, chat *chats.Chat, r run.Run) (string, error) {
	roles := &prompt.Roles{Lookup: gh.Permission}
	fresh := func(entries []prompt.Entry) []prompt.Entry {
		var kept []prompt.Entry
		for _, entry := range entries {
			if entry.At.After(chat.Since) && !access.IsGardener(entry.Author, w.Bot) {
				kept = append(kept, entry)
			}
		}
		return kept
	}
	var parts []string
	if r.PR != 0 {
		comments, err := gh.Comments(ctx, r.PR)
		if err != nil {
			return "", err
		}
		reviews, err := gh.Reviews(ctx, r.PR)
		if err != nil {
			return "", err
		}
		reviewComments, err := gh.ReviewComments(ctx, r.PR)
		if err != nil {
			return "", err
		}
		entries := fresh(append(prompt.CommentEntries(comments, 0), prompt.ReviewEntries(reviews, reviewComments)...))
		if len(entries) > 0 {
			parts = append(parts, prompt.RenderThread(ctx, fmt.Sprintf("On pull request #%d", r.PR), entries, roles))
		}
	}
	if r.Issue != 0 {
		comments, err := gh.Comments(ctx, r.Issue)
		if err != nil {
			return "", err
		}
		if entries := fresh(prompt.CommentEntries(comments, 0)); len(entries) > 0 {
			parts = append(parts, prompt.RenderThread(ctx, fmt.Sprintf("On issue #%d", r.Issue), entries, roles))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n")), nil
}

// fail reports a run that could not be carried out on its thread.
func (w *Worker) fail(ctx context.Context, publisher *publish.Publisher, r run.Run, reason string) (publish.Outcome, error) {
	return publisher.Fail(ctx, r, reason)
}
