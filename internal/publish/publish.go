// Package publish puts a run's result on GitHub: it commits what the agent
// changed with the chat's trusted git directory, pushes the gardener branch,
// and opens or updates the pull request, the task's issue, or the answer to
// a request. It never runs code from the repository.
package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lutrarutra/codeflower-gardener/internal/agentrun"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// API is what publishing needs from GitHub; *github.Client has it.
type API interface {
	PullRequests(ctx context.Context, branch, state string) ([]github.PullRequest, error)
	CreatePullRequest(ctx context.Context, title, body, head, base string) (github.PullRequest, error)
	UpdateIssue(ctx context.Context, number int, title, body string) error
	CreateIssue(ctx context.Context, title, body string, labels []string) (github.Issue, error)
	Issues(ctx context.Context, label string) ([]github.Issue, error)
	CreateComment(ctx context.Context, number int, body string) (github.Comment, error)
	UpdateComment(ctx context.Context, id int64, body string) error
	AddLabels(ctx context.Context, number int, labels []string) error
	EnsureLabel(ctx context.Context, name, color, description string) error
}

// Git commits and pushes; *workspace.Workspace has it.
type Git interface {
	Commit(ctx context.Context, message, name, email string) (string, error)
	Push(ctx context.Context, branch string, force bool) error
	RemoteHead(ctx context.Context, branch string) (string, error)
}

// Label marks the gardener's pull requests and issues.
const Label = "gardener"

// Forbidden are paths the gardener never pushes: its App has no workflows
// permission, and a change to CI must come from a person.
var Forbidden = []string{".github/workflows/"}

// Publisher publishes one run.
type Publisher struct {
	API API
	Git Git
	// Bot is the gardener's login and BotID its user id, for the commit
	// author.
	Bot   string
	BotID int64
	// Project is the code flower project the chat is in, for the footer.
	Project string
	// Web is GitHub's site, for links (https://github.com).
	Web string
	Log io.Writer
}

// Outcome says what publishing did.
type Outcome struct {
	Message string
	// Failed is set when the run did not finish or its result could not be
	// published.
	Failed bool
	// PR is the pull request the work is on now; Head the commit pushed.
	PR   int
	Head string
}

// Publish publishes a run's result folder.
func (p *Publisher) Publish(ctx context.Context, r run.Run, resultDir string) (Outcome, error) {
	status, err := agentrun.ReadStatus(resultDir)
	if errors.Is(err, os.ErrNotExist) {
		return p.Fail(ctx, r, "the run ended without a result (see the gardener's log)")
	}
	if err != nil {
		return Outcome{}, err
	}
	if status.Skipped {
		return Outcome{Message: "Skipped: " + status.Reason}, nil
	}
	summary := readSummary(resultDir)
	result := agentrun.ReadAgentResult(resultDir)
	usage := readUsage(resultDir)

	switch status.Exit {
	case 0, 2: // done, or not done: publish what there is, and say so
	case 3:
		return p.Fail(ctx, r, fmt.Sprintf("%s is not signed in. Whoever runs the gardener can sign it in with `codeflower-gardener login %s`, or add its API key to the gardener's secrets.env", r.Settings.Agent, repoOf(r)))
	case 130:
		return p.Fail(ctx, r, fmt.Sprintf("the run was interrupted or hit its time limit (%s)", r.Settings.Timeout.String()))
	default:
		if strings.Contains(status.Message, agentrun.LeaseMessage) {
			return p.Fail(ctx, r, "the chat is open in a window (VS Code or codeflower client) on the gardener's machine. Close it there, then mention me again")
		}
		reason := fmt.Sprintf("codeflower task failed (exit %d)", status.Exit)
		if status.Message != "" {
			reason += ": " + status.Message
		}
		return p.Fail(ctx, r, reason)
	}
	if status.Exit == 2 {
		summary = "> [!WARNING]\n> The agent did not finish the work: it judged it impossible, or ran out of rounds or time. What it did is below.\n\n" + summary
	}
	if status.Refused != "" {
		return p.Fail(ctx, r, status.Refused)
	}
	if bad := forbidden(status.Files); len(bad) > 0 {
		return p.Fail(ctx, r, fmt.Sprintf("the agent changed %s, which the gardener never pushes", strings.Join(bad, ", ")))
	}

	footer := p.Footer(r, usage)
	switch {
	case r.PR != 0:
		return p.reply(ctx, r, status, result, summary, footer)
	case status.Changed:
		return p.pullRequest(ctx, r, status, title(r, result, status), summary, footer)
	case r.Issue != 0:
		return p.answer(ctx, r, "I made no changes.\n\n"+summary, footer)
	case r.Output == "issue":
		return p.taskIssue(ctx, r, status, title(r, result, status), summary, footer)
	default:
		return Outcome{Message: "No changes: nothing to publish.\n\n" + summary}, nil
	}
}

func repoOf(r run.Run) string { return r.Repo }

// pullRequest commits the changes on the run's branch from the commit the
// agent started from, force-pushes it, and opens or updates the pull
// request.
func (p *Publisher) pullRequest(ctx context.Context, r run.Run, status agentrun.Status, title, summary, footer string) (Outcome, error) {
	head, err := p.commit(ctx, r, title, true)
	if err != nil {
		return p.Fail(ctx, r, err.Error())
	}
	m := marker.Marker{Kind: originKind(r), Task: r.Task, Issue: r.Issue, Agent: r.Settings.Agent, Model: r.Settings.Model, Effort: r.Settings.Effort, Target: status.Target, Chat: r.Chat}
	body := summary
	if r.Issue != 0 {
		body = fmt.Sprintf("Closes #%d\n\n%s", r.Issue, summary)
	}
	body = body + "\n\n" + footer + "\n" + marker.Encode(m)
	open, err := p.API.PullRequests(ctx, r.Branch, "open")
	if err != nil {
		return Outcome{}, err
	}
	var number int
	var url string
	if len(open) > 0 {
		number, url = open[0].Number, open[0].HTMLURL
		if err := p.API.UpdateIssue(ctx, number, title, body); err != nil {
			return Outcome{}, err
		}
	} else {
		pr, err := p.API.CreatePullRequest(ctx, title, body, r.Branch, r.Base)
		if err != nil {
			return Outcome{}, err
		}
		number, url = pr.Number, pr.HTMLURL
	}
	if err := p.API.EnsureLabel(ctx, Label, "2da44e", "Made by codeflower-gardener"); err == nil {
		_ = p.API.AddLabels(ctx, number, []string{Label})
	}
	if r.Issue != 0 {
		if _, err := p.answer(ctx, r, fmt.Sprintf("I opened #%d for this. Comment there to ask for changes.\n\n%s", number, summary), footer); err != nil {
			return Outcome{}, err
		}
	}
	return Outcome{Message: fmt.Sprintf("Pull request #%d: %s", number, url), PR: number, Head: head}, nil
}

// originKind is the kind a pull request's marker records: what its chat
// was started for.
func originKind(r run.Run) string {
	if r.Issue != 0 {
		return run.KindIssue
	}
	return run.KindTask
}

// reply commits the changes on the pull request's branch, which must still
// be where the agent started, and answers the request.
func (p *Publisher) reply(ctx context.Context, r run.Run, status agentrun.Status, result agentrun.AgentResult, summary, footer string) (Outcome, error) {
	if !status.Changed {
		outcome, err := p.answer(ctx, r, "I made no changes.\n\n"+summary, footer)
		outcome.PR, outcome.Head = r.PR, status.Base
		return outcome, err
	}
	head, err := p.Git.RemoteHead(ctx, r.Branch)
	if err != nil {
		return Outcome{}, err
	}
	if head != status.Base {
		return p.Fail(ctx, r, "the branch moved while I was working, so I did not push my changes. Mention me again to go on from the new commits")
	}
	// The commit says what changed, in the agent's title; the asker is the
	// fallback.
	message := strings.TrimSpace(result.Title)
	if message == "" {
		message = "Follow-up for @" + strings.Join(r.Senders, ", @")
	}
	sha, err := p.commit(ctx, r, message, false)
	if err != nil {
		return p.Fail(ctx, r, err.Error())
	}
	outcome, err := p.answer(ctx, r, fmt.Sprintf("I pushed %s.\n\n%s", sha, summary), footer)
	outcome.PR, outcome.Head = r.PR, sha
	return outcome, err
}

// taskIssue writes a task's report as its issue: the open one with its
// marker gets a comment and the latest text, else a new issue opens.
func (p *Publisher) taskIssue(ctx context.Context, r run.Run, status agentrun.Status, title, summary, footer string) (Outcome, error) {
	if err := p.API.EnsureLabel(ctx, Label, "2da44e", "Made by codeflower-gardener"); err != nil {
		return Outcome{}, err
	}
	m := marker.Marker{Kind: run.KindTask, Task: r.Task, Agent: r.Settings.Agent, Model: r.Settings.Model, Target: status.Target, Chat: r.Chat}
	body := summary + "\n\n" + footer + "\n" + marker.Encode(m)
	issues, err := p.API.Issues(ctx, Label)
	if err != nil {
		return Outcome{}, err
	}
	for _, issue := range issues {
		if found, ok := marker.Find(issue.Body); ok && found.Kind == run.KindTask && found.Task == r.Task && issue.PullRequest == nil {
			if err := p.API.UpdateIssue(ctx, issue.Number, title, body); err != nil {
				return Outcome{}, err
			}
			if _, err := p.API.CreateComment(ctx, issue.Number, "Updated by the latest run.\n\n"+footer); err != nil {
				return Outcome{}, err
			}
			return Outcome{Message: fmt.Sprintf("Updated issue #%d: %s", issue.Number, issue.HTMLURL)}, nil
		}
	}
	issue, err := p.API.CreateIssue(ctx, title, body, []string{Label})
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Message: fmt.Sprintf("Opened issue #%d: %s", issue.Number, issue.HTMLURL)}, nil
}

// answer replaces the acknowledgement with the result (or writes a new
// comment when there is none); earlier requests the run also answered point
// to it.
func (p *Publisher) answer(ctx context.Context, r run.Run, text, footer string) (Outcome, error) {
	body := text + "\n\n" + footer + "\n" + marker.Encode(marker.Marker{Kind: "ack", Run: r.ID, Chat: r.Chat})
	if r.Thread == 0 {
		return Outcome{Message: text}, nil
	}
	if r.Ack != 0 {
		if err := p.API.UpdateComment(ctx, r.Ack, body); err != nil {
			return Outcome{}, err
		}
	} else if _, err := p.API.CreateComment(ctx, r.Thread, body); err != nil {
		return Outcome{}, err
	}
	if len(r.Acks) > 0 {
		link := fmt.Sprintf("%s/%s/issues/%d#issuecomment-%d", p.web(), r.Repo, r.Thread, r.Ack)
		for _, earlier := range r.Acks {
			note := fmt.Sprintf("🌱 Answered together with a later request: [see the answer](%s).\n\n%s", link,
				marker.Encode(marker.Marker{Kind: "ack", Run: r.ID, Chat: r.Chat}))
			if err := p.API.UpdateComment(ctx, earlier, note); err != nil && p.Log != nil {
				fmt.Fprintf(p.Log, "%s: updating comment %d: %v\n", r.Repo, earlier, err)
			}
		}
	}
	return Outcome{Message: fmt.Sprintf("Answered on #%d.", r.Thread)}, nil
}

func (p *Publisher) web() string {
	if p.Web == "" {
		return "https://github.com"
	}
	return strings.TrimSuffix(p.Web, "/")
}

// Fail reports a run that could not be carried out or published, on its
// thread when it has one.
func (p *Publisher) Fail(ctx context.Context, r run.Run, reason string) (Outcome, error) {
	text := "⚠️ The gardener could not finish: " + strings.TrimSuffix(reason, ".") + "."
	if r.Thread != 0 {
		if _, err := p.answer(ctx, r, text, p.Footer(r, Usage{})); err != nil {
			return Outcome{}, err
		}
	}
	return Outcome{Message: text, Failed: true}, nil
}

// commit commits what the agent changed and pushes the run's branch.
func (p *Publisher) commit(ctx context.Context, r run.Run, title string, force bool) (string, error) {
	name, email := p.identity()
	message := title + "\n\n" + fmt.Sprintf("Made by codeflower-gardener with %s.", agentText(r))
	sha, err := p.Git.Commit(ctx, message, name, email)
	if err != nil {
		return "", err
	}
	if err := p.Git.Push(ctx, r.Branch, force); err != nil {
		return "", fmt.Errorf("pushing %s: %w", r.Branch, err)
	}
	return sha, nil
}

func (p *Publisher) identity() (string, string) {
	if p.Bot == "" {
		return "codeflower-gardener", "codeflower-gardener@users.noreply.github.com"
	}
	if p.BotID != 0 {
		return p.Bot, fmt.Sprintf("%d+%s@users.noreply.github.com", p.BotID, p.Bot)
	}
	return p.Bot, p.Bot + "@users.noreply.github.com"
}

func forbidden(files []string) []string {
	var bad []string
	for _, file := range files {
		for _, prefix := range Forbidden {
			if file != "" && strings.HasPrefix(file, prefix) {
				bad = append(bad, file)
			}
		}
	}
	return bad
}

func title(r run.Run, result agentrun.AgentResult, status agentrun.Status) string {
	switch {
	case r.Kind == run.KindTask && r.Title != "":
		return strings.ReplaceAll(r.Title, "{{target}}", status.Target)
	case strings.TrimSpace(result.Title) != "":
		if r.Issue != 0 {
			return fmt.Sprintf("%s (#%d)", strings.TrimSpace(result.Title), r.Issue)
		}
		return strings.TrimSpace(result.Title)
	case r.Issue != 0:
		return fmt.Sprintf("Fix #%d: %s", r.Issue, r.Title)
	default:
		return "gardener: " + r.Task
	}
}

func readSummary(resultDir string) string {
	data, err := os.ReadFile(filepath.Join(resultDir, agentrun.SummaryFile))
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return "_The agent wrote no summary._"
	}
	return marker.Strip(string(data))
}

// Usage is the run's token count and cost, from codeflower's task result.
type Usage struct {
	Tokens int64
	Cost   float64
	// Currency is set when the agent reported a cost.
	Currency string
}

func readUsage(resultDir string) Usage {
	var result struct {
		Usage *struct {
			Totals struct {
				Tokens struct {
					Total int64 `json:"totalTokens"`
				} `json:"tokens"`
				Cost *struct {
					Amount   float64 `json:"amount"`
					Currency string  `json:"currency"`
				} `json:"cost"`
			} `json:"totals"`
		} `json:"usage"`
	}
	data, err := os.ReadFile(filepath.Join(resultDir, agentrun.TaskFile))
	if err != nil || json.Unmarshal(data, &result) != nil || result.Usage == nil {
		return Usage{}
	}
	usage := Usage{Tokens: result.Usage.Totals.Tokens.Total}
	if cost := result.Usage.Totals.Cost; cost != nil {
		usage.Cost, usage.Currency = cost.Amount, cost.Currency
	}
	return usage
}

// Footer is the small print under the gardener's texts.
func (p *Publisher) Footer(r run.Run, usage Usage) string {
	parts := []string{"🌱 codeflower-gardener"}
	switch {
	case r.Kind == run.KindTask:
		parts = append(parts, "task `"+r.Task+"`")
	case r.Kind == run.KindIssue:
		parts = append(parts, fmt.Sprintf("issue #%d", r.Issue))
	case len(r.Senders) > 0:
		parts = append(parts, "for @"+strings.Join(r.Senders, ", @"))
	}
	parts = append(parts, agentText(r))
	if p.Project != "" {
		parts = append(parts, fmt.Sprintf("chat `%s` in project `%s`", r.Chat, p.Project))
	}
	if usage.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%s tokens", humanCount(usage.Tokens)))
	}
	if usage.Currency != "" {
		parts = append(parts, fmt.Sprintf("~%.2f %s", usage.Cost, usage.Currency))
	}
	return "<sub>" + strings.Join(parts, " · ") + "</sub>"
}

func agentText(r run.Run) string {
	text := r.Settings.Agent
	var details []string
	for _, value := range []string{r.Settings.Model, r.Settings.Effort} {
		if value != "" {
			details = append(details, value)
		}
	}
	if len(details) > 0 {
		text += " (" + strings.Join(details, ", ") + ")"
	}
	return text
}

func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}
