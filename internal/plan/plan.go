// Package plan decides what the gardener does about an event: which scheduled
// tasks are due, whether a label, comment or review starts a chat or
// continues one, and who may ask. It returns the runs for the queue; the
// worker carries them out.
package plan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/access"
	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/prompt"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// API is what planning needs from GitHub; *github.Client has it.
type API interface {
	access.API
	Repository(ctx context.Context) (github.Repository, error)
	File(ctx context.Context, path, ref string) ([]byte, error)
	Issue(ctx context.Context, number int) (github.Issue, error)
	PullRequest(ctx context.Context, number int) (github.PullRequest, error)
	PullRequests(ctx context.Context, branch, state string) ([]github.PullRequest, error)
	Reviews(ctx context.Context, number int) ([]github.Review, error)
	ReviewComments(ctx context.Context, number int) ([]github.ReviewComment, error)
	CreateComment(ctx context.Context, number int, body string) (github.Comment, error)
	React(ctx context.Context, kind string, id int64, content string) error
	ReactIssue(ctx context.Context, number int, content string) error
}

// Chats finds the gardener's chats; *chats.Store has it.
type Chats interface {
	Get(repo, id string) (*chats.Chat, error)
}

// Labels and branches the gardener uses.
const (
	// NeedsDecision on a gardener PR keeps scheduled runs from replacing it.
	NeedsDecision = "gardener:needs-decision"
	// BranchPrefix starts every branch the gardener pushes.
	BranchPrefix = "gardener/"
)

// Planner plans the runs for one repository's events.
type Planner struct {
	API API
	// Repo is OWNER/NAME.
	Repo string
	// Bot is the gardener's login (APP-SLUG[bot]); its comments count
	// towards the limits, and only its pull requests are followed up.
	Bot   string
	Chats Chats
	// Checker tests credentials.
	Checker *preflight.Checker
	Now     func() time.Time
	Log     io.Writer
}

// Result is the plan.
type Result struct {
	Runs []run.Run
	// Notes say what was decided and why.
	Notes []string
	// Failures are scheduled or dispatched tasks that cannot start.
	Failures []string
}

func (p *Planner) note(result *Result, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	result.Notes = append(result.Notes, line)
	if p.Log != nil {
		fmt.Fprintf(p.Log, "%s: %s\n", p.Repo, line)
	}
}

// state is what one planning pass has read.
type state struct {
	config *config.Config
	base   string
	roles  *prompt.Roles
}

// Plan decides the runs for an event.
func (p *Planner) Plan(ctx context.Context, e event.Event) (Result, error) {
	var result Result
	if e.Kind == event.Unsupported {
		return result, nil
	}
	if e.Kind != event.Schedule && e.Kind != event.Dispatch && e.Sender.IsBot() {
		p.note(&result, "Ignored: the event comes from a bot (@%s).", e.Sender.Login)
		return result, nil
	}
	repository, err := p.API.Repository(ctx)
	if err != nil {
		return result, err
	}
	data, err := p.API.File(ctx, config.Path, repository.DefaultBranch)
	if github.IsNotFound(err) {
		if e.Kind == event.Dispatch {
			return result, fmt.Errorf("%s is missing on %s", config.Path, repository.DefaultBranch)
		}
		if e.Kind != event.Schedule {
			p.note(&result, "No %s on %s: nothing to do.", config.Path, repository.DefaultBranch)
		}
		return result, nil
	}
	if err != nil {
		return result, err
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return result, fmt.Errorf("%s on %s: %w", config.Path, repository.DefaultBranch, err)
	}
	s := &state{config: cfg, base: repository.DefaultBranch, roles: &prompt.Roles{Lookup: p.API.Permission}}

	switch e.Kind {
	case event.Schedule:
		for _, name := range cfg.TaskNames() {
			schedule, _ := config.ParseSchedule(cfg.Tasks[name].Schedule)
			if schedule.Slot(p.Repo, name).DueBetween(e.Since, p.Now()) {
				p.planTask(ctx, s, name, false, &result)
			}
		}
	case event.Dispatch:
		switch {
		case e.Task == event.DoctorTask:
			p.doctor(ctx, s, &result)
		case cfg.Tasks[e.Task] != nil:
			p.planTask(ctx, s, e.Task, true, &result)
		default:
			return result, fmt.Errorf("no task %q in %s (tasks: %s, or doctor)", e.Task, config.Path, strings.Join(cfg.TaskNames(), ", "))
		}
	case event.IssueLabeled:
		if !cfg.IssuesEnabled() {
			p.note(&result, "Issue runs are off (`issues.enabled` in %s).", config.Path)
		} else if !strings.EqualFold(e.Label, cfg.IssueLabel()) {
			p.note(&result, "Label %q is not the gardener's (%q).", e.Label, cfg.IssueLabel())
		} else {
			err = p.planIssue(ctx, s, e, &result)
		}
	case event.IssueComment:
		if !event.Mentions(e.Body, cfg.TriggerPhrase()) {
			// Not for the gardener: most comments are not.
		} else if !cfg.IssuesEnabled() {
			p.note(&result, "Issue runs are off (`issues.enabled` in %s).", config.Path)
		} else {
			err = p.planIssue(ctx, s, e, &result)
		}
	case event.PRComment, event.PRReview:
		err = p.planReplyEvent(ctx, s, e, &result)
	}
	for index := range result.Runs {
		result.Runs[index].Concurrent = cfg.Limits.Concurrent
	}
	return result, err
}

// stamp names a scheduled run's chat.
func stamp(t time.Time) string { return t.UTC().Format("20060102-1504") }

// runID names a run: its chat and when it was planned.
func (p *Planner) runID(chat string) string {
	return fmt.Sprintf("%s-%d", chat, p.Now().UnixNano()/int64(time.Millisecond))
}

// planTask adds a scheduled or dispatched task's run, unless an open pull
// request already holds its work. Each run is a new chat.
func (p *Planner) planTask(ctx context.Context, s *state, name string, forced bool, result *Result) {
	task := s.config.Tasks[name]
	settings := s.config.TaskSettings(name)
	branch := BranchPrefix + name
	chat := "task-" + name + "-" + stamp(p.Now())
	r := run.Run{
		ID: p.runID(chat), Repo: p.Repo, Kind: run.KindTask, Chat: chat, Task: name, Base: s.base, Ref: s.base, Branch: branch,
		Settings: settings, Check: task.Check, Output: task.TaskOutput(), Title: task.Title,
	}
	open, err := p.API.PullRequests(ctx, branch, "open")
	if err != nil {
		result.Failures = append(result.Failures, fmt.Sprintf("task %s: listing its pull requests: %v", name, err))
		return
	}
	if len(open) > 0 && !forced {
		pr := open[0]
		if pr.HasLabel(NeedsDecision) {
			p.note(result, "Task %s: skipped, #%d waits for a decision (%s).", name, pr.Number, NeedsDecision)
			return
		}
		if task.Check == "" {
			p.note(result, "Task %s: skipped, #%d is still open. Merge or close it, or comment on it.", name, pr.Number)
			return
		}
		if m, ok := marker.Find(pr.Body); ok {
			r.Target = m.Target // the worker skips this target again
		}
	}
	if task.Check != "" && !forced {
		closed, err := p.API.PullRequests(ctx, branch, "closed")
		if err == nil {
			for _, pr := range closed {
				if pr.MergedAt != nil {
					continue
				}
				if m, ok := marker.Find(pr.Body); ok && m.Target != "" {
					r.Declined = append(r.Declined, m.Target)
				}
			}
		}
	}
	if check := p.Checker.Check(ctx, settings.Agent); !check.OK {
		result.Failures = append(result.Failures, fmt.Sprintf("task %s: %s", name, check.Message))
		return
	}
	text, err := p.API.File(ctx, task.Prompt, s.base)
	if err != nil {
		result.Failures = append(result.Failures, fmt.Sprintf("task %s: reading its prompt %s: %v", name, task.Prompt, err))
		return
	}
	r.Source = string(text)
	p.note(result, "Task %s: runs with %s.", name, describe(settings))
	result.Runs = append(result.Runs, r)
}

// chat reads a chat that was started, or nil.
func (p *Planner) chat(id string) *chats.Chat {
	if p.Chats == nil {
		return nil
	}
	chat, err := p.Chats.Get(p.Repo, id)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && p.Log != nil {
			fmt.Fprintf(p.Log, "%s: chat %s: %v\n", p.Repo, id, err)
		}
		return nil
	}
	if !chat.Started() {
		return nil
	}
	return chat
}

// planIssue adds a run for a label or a mention on an issue: it continues
// the issue's chat (on its pull request when there is one open), or starts
// it.
func (p *Planner) planIssue(ctx context.Context, s *state, e event.Event, result *Result) error {
	issue, err := p.API.Issue(ctx, e.Number)
	if err != nil {
		return err
	}
	if issue.State != "open" {
		p.note(result, "Issue #%d is closed.", issue.Number)
		return nil
	}
	ok, err := p.allowed(ctx, s.config.IssueAccess(), e, "issue runs", result)
	if err != nil || !ok {
		return err
	}
	branch := fmt.Sprintf("%sissue-%d", BranchPrefix, issue.Number)
	open, err := p.API.PullRequests(ctx, branch, "open")
	if err != nil {
		return err
	}
	if len(open) > 0 {
		// The work is on its pull request: continue it there.
		p.note(result, "Issue #%d already has #%d: continuing there.", issue.Number, open[0].Number)
		return p.planReply(ctx, s, e, open[0].Number, result)
	}
	if ok, err := p.withinLimits(ctx, s, issue.Number, result); err != nil || !ok {
		return err
	}
	chatID := fmt.Sprintf("issue-%d", issue.Number)
	if chat := p.chat(chatID); chat != nil {
		// Answers to the agent's questions, or more to do: the same chat
		// goes on, from the default branch.
		settings := p.followUpSettings(s, chat)
		if !p.credentialsReady(ctx, settings.Agent, issue.Number, result) {
			return nil
		}
		r := run.Run{
			ID: p.runID(chatID), Repo: p.Repo, Kind: run.KindFollowUp, Chat: chatID, Issue: issue.Number, Base: s.base, Ref: s.base,
			Branch: branch, Settings: settings, Title: issue.Title, Senders: []string{e.Sender.Login}, Thread: issue.Number,
			Request: p.labelledAgain(e),
		}
		if err := p.acknowledge(ctx, &r, e); err != nil {
			return err
		}
		p.note(result, "Issue #%d: continues its chat with %s, for @%s.", issue.Number, describe(settings), e.Sender.Login)
		result.Runs = append(result.Runs, r)
		return nil
	}
	settings := s.config.IssueSettings()
	if !p.credentialsReady(ctx, settings.Agent, issue.Number, result) {
		return nil
	}
	var extra string
	if s.config.Issues.Prompt != "" {
		text, err := p.API.File(ctx, s.config.Issues.Prompt, s.base)
		if err != nil {
			return fmt.Errorf("reading %s (issues.prompt): %w", s.config.Issues.Prompt, err)
		}
		extra = string(text)
	}
	comments, err := p.API.Comments(ctx, issue.Number)
	if err != nil {
		return err
	}
	r := run.Run{
		ID: p.runID(chatID), Repo: p.Repo, Kind: run.KindIssue, Chat: chatID, Issue: issue.Number, Base: s.base, Ref: s.base,
		Branch: branch, Settings: settings, Title: issue.Title, Senders: []string{e.Sender.Login}, Thread: issue.Number, Source: extra,
		Files: map[string]string{
			"issue.md":  prompt.RenderIssue(ctx, issue, s.roles),
			"thread.md": prompt.RenderThread(ctx, fmt.Sprintf("Discussion on issue #%d", issue.Number), prompt.CommentEntries(comments, 0), s.roles),
		},
	}
	if err := p.acknowledge(ctx, &r, e); err != nil {
		return err
	}
	p.note(result, "Issue #%d: starts a chat with %s, for @%s.", issue.Number, describe(settings), e.Sender.Login)
	result.Runs = append(result.Runs, r)
	return nil
}

// labelledAgain is what a follow-up says when it was started by a label, not
// a comment.
func (p *Planner) labelledAgain(e event.Event) string {
	if e.Kind != event.IssueLabeled {
		return ""
	}
	return fmt.Sprintf("@%s labelled issue #%d again: continue the work, taking its latest discussion into account.", e.Sender.Login, e.Number)
}

// followUpSettings are a follow-up's settings: the chat's agent, model and
// effort, then replies, the chat's task or issue settings, and defaults.
func (p *Planner) followUpSettings(s *state, chat *chats.Chat) config.Settings {
	var origin config.Settings
	if chat.Task != "" && s.config.Tasks[chat.Task] != nil {
		origin = s.config.Tasks[chat.Task].Settings
	} else if chat.Issue > 0 && s.config.Issues != nil {
		origin = s.config.Issues.Settings
	}
	origin.Agent, origin.Model, origin.Effort = first(chat.Agent, origin.Agent), first(chat.Model, origin.Model), first(chat.Effort, origin.Effort)
	return s.config.ReplySettings(origin)
}

// planReplyEvent handles a comment or review on a pull request.
func (p *Planner) planReplyEvent(ctx context.Context, s *state, e event.Event, result *Result) error {
	trigger := s.config.TriggerPhrase()
	asked := event.Mentions(e.Body, trigger)
	if !asked && e.Kind == event.PRReview {
		if e.ChangesRequested() {
			asked = true
		} else if comments, err := p.reviewComments(ctx, e.Number, e.CommentID); err == nil {
			for _, comment := range comments {
				asked = asked || event.Mentions(comment.Body, trigger)
			}
		}
	}
	if !asked {
		return nil
	}
	return p.planReply(ctx, s, e, e.Number, result)
}

// planReply adds a run on a gardener pull request: it continues the chat
// that made it, or, when that chat is gone, starts one that reads the pull
// request's discussion.
func (p *Planner) planReply(ctx context.Context, s *state, e event.Event, number int, result *Result) error {
	if !s.config.RepliesEnabled() {
		p.note(result, "Replies are off (`replies.enabled` in %s).", config.Path)
		return nil
	}
	pr, err := p.API.PullRequest(ctx, number)
	if err != nil {
		return err
	}
	m, isGardener := marker.Find(pr.Body)
	switch {
	case !isGardener || (m.Kind != run.KindTask && m.Kind != run.KindIssue):
		p.note(result, "#%d is not a gardener pull request.", number)
		return nil
	case !strings.HasPrefix(pr.Head.Ref, BranchPrefix) || pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, p.Repo):
		p.note(result, "#%d is not on a gardener branch of this repository.", number)
		return nil
	case p.Bot != "" && !strings.EqualFold(pr.User.Login, p.Bot):
		p.note(result, "#%d was opened by @%s, not by the gardener.", number, pr.User.Login)
		return nil
	case pr.State != "open":
		p.note(result, "#%d is closed.", number)
		return nil
	}
	ok, err := p.allowed(ctx, s.config.ReplyAccess(), e, "gardener runs on pull requests", result)
	if err != nil || !ok {
		return err
	}
	if ok, err := p.withinLimits(ctx, s, number, result); err != nil || !ok {
		return err
	}

	// The chat that made the pull request, or one a lost chat was replaced
	// with.
	var chat *chats.Chat
	if m.Chat != "" {
		chat = p.chat(m.Chat)
	}
	if chat == nil {
		chat = p.chat(fmt.Sprintf("pr-%d", number))
	}
	if chat != nil {
		settings := p.followUpSettings(s, chat)
		if !p.credentialsReady(ctx, settings.Agent, number, result) {
			return nil
		}
		r := run.Run{
			ID: p.runID(chat.ID), Repo: p.Repo, Kind: run.KindFollowUp, Chat: chat.ID, Task: m.Task, Issue: m.Issue, PR: number,
			Base: s.base, Ref: pr.Head.Ref, Branch: pr.Head.Ref, Settings: settings, Target: m.Target,
			Senders: []string{e.Sender.Login}, Thread: number, Request: p.labelledAgain(e),
		}
		if err := p.acknowledge(ctx, &r, e); err != nil {
			return err
		}
		p.note(result, "#%d: continues chat %s with %s, for @%s.", number, chat.ID, describe(settings), e.Sender.Login)
		result.Runs = append(result.Runs, r)
		return nil
	}

	// No chat: a new one that reads what happened from files.
	var origin config.Settings
	if m.Kind == run.KindTask && s.config.Tasks[m.Task] != nil {
		origin = s.config.Tasks[m.Task].Settings
	} else if m.Kind == run.KindIssue && s.config.Issues != nil {
		origin = s.config.Issues.Settings
	}
	origin.Agent, origin.Model, origin.Effort = first(m.Agent, origin.Agent), first(m.Model, origin.Model), first(m.Effort, origin.Effort)
	settings := s.config.ReplySettings(origin)
	if !p.credentialsReady(ctx, settings.Agent, number, result) {
		return nil
	}
	files := map[string]string{"pr.md": prompt.RenderPR(pr)}
	if m.Kind == run.KindTask && s.config.Tasks[m.Task] != nil {
		if text, err := p.API.File(ctx, s.config.Tasks[m.Task].Prompt, s.base); err == nil {
			files["task.md"] = string(text)
		}
	}
	if m.Issue > 0 {
		if issue, err := p.API.Issue(ctx, m.Issue); err == nil {
			files["issue.md"] = prompt.RenderIssue(ctx, issue, s.roles)
			if comments, err := p.API.Comments(ctx, m.Issue); err == nil {
				files["issue-thread.md"] = prompt.RenderThread(ctx, fmt.Sprintf("Discussion on issue #%d", m.Issue), prompt.CommentEntries(comments, 0), s.roles)
			}
		}
	}
	comments, err := p.API.Comments(ctx, number)
	if err != nil {
		return err
	}
	reviews, err := p.API.Reviews(ctx, number)
	if err != nil {
		return err
	}
	reviewComments, err := p.API.ReviewComments(ctx, number)
	if err != nil {
		return err
	}
	entries := append(prompt.CommentEntries(comments, 0), prompt.ReviewEntries(reviews, reviewComments)...)
	files["thread.md"] = prompt.RenderThread(ctx, fmt.Sprintf("Discussion on pull request #%d", number), entries, s.roles)

	request := e.Body
	if e.Kind == event.IssueLabeled {
		request = p.labelledAgain(e)
	}
	var requestComments []github.ReviewComment
	if e.Kind == event.PRReview {
		for _, comment := range reviewComments {
			if comment.PullRequestReviewID == e.CommentID {
				requestComments = append(requestComments, comment)
			}
		}
	}
	files["request.md"] = prompt.RenderRequest(ctx, e.Sender, request, requestComments, s.roles)
	inline := strings.TrimSpace(request)
	if len(requestComments) > 0 {
		inline = "" // a review with diff comments: read request.md
	}
	chatID := fmt.Sprintf("pr-%d", number)
	r := run.Run{
		ID: p.runID(chatID), Repo: p.Repo, Kind: run.KindReply, Chat: chatID, Task: m.Task, Issue: m.Issue, PR: number,
		Base: s.base, Ref: pr.Head.Ref, Branch: pr.Head.Ref, Settings: settings, Target: m.Target,
		Senders: []string{e.Sender.Login}, Thread: number, Request: inline, Files: files,
	}
	if err := p.acknowledge(ctx, &r, e); err != nil {
		return err
	}
	p.note(result, "#%d: its chat is gone; starts chat %s with %s, for @%s.", number, chatID, describe(settings), e.Sender.Login)
	result.Runs = append(result.Runs, r)
	return nil
}

func (p *Planner) reviewComments(ctx context.Context, number int, review int64) ([]github.ReviewComment, error) {
	all, err := p.API.ReviewComments(ctx, number)
	if err != nil {
		return nil, err
	}
	var own []github.ReviewComment
	for _, comment := range all {
		if comment.PullRequestReviewID == review {
			own = append(own, comment)
		}
	}
	return own, nil
}

// allowed checks the sender against rules, answering collaborators the rules
// leave out.
func (p *Planner) allowed(ctx context.Context, rules config.Access, e event.Event, what string, result *Result) (bool, error) {
	decision, err := access.Check(ctx, p.API, e.Sender, rules, what)
	if err != nil {
		return false, err
	}
	if decision.Allowed {
		return true, nil
	}
	p.note(result, "@%s (%s) may not start %s.", e.Sender.Login, decision.Role, what)
	if decision.Explain != "" {
		_, err = p.API.CreateComment(ctx, e.Number, decision.Explain+marker.Encode(marker.Marker{Kind: "notice"}))
	}
	return false, err
}

// withinLimits checks the limits, answering once when one is reached.
func (p *Planner) withinLimits(ctx context.Context, s *state, thread int, result *Result) (bool, error) {
	ok, message, err := access.Limit(ctx, p.API, s.config.Limits, thread, p.Bot, p.Now())
	if err != nil || ok {
		return ok, err
	}
	p.note(result, "%s", message)
	comments, err := p.API.Comments(ctx, thread)
	if err != nil {
		return false, err
	}
	for index := len(comments) - 1; index >= 0; index-- {
		if access.IsGardener(comments[index].User, p.Bot) {
			if m, found := marker.Find(comments[index].Body); found && m.Kind == "limit" {
				return false, nil // said so already
			}
			break
		}
	}
	_, err = p.API.CreateComment(ctx, thread, message+marker.Encode(marker.Marker{Kind: "limit"}))
	return false, err
}

// credentialsReady runs the preflight for a run someone asked for,
// explaining a problem on the thread.
func (p *Planner) credentialsReady(ctx context.Context, agent string, thread int, result *Result) bool {
	check := p.Checker.Check(ctx, agent)
	if check.OK {
		return true
	}
	p.note(result, "Cannot start: %s.", check.Message)
	text := fmt.Sprintf("The gardener cannot start: %s. Whoever runs the gardener can fix this on its machine (`codeflower-gardener doctor` says how).", check.Message)
	if _, err := p.API.CreateComment(ctx, thread, text+marker.Encode(marker.Marker{Kind: "notice"})); err != nil {
		p.note(result, "Could not comment: %v", err)
	}
	return false
}

// acknowledge reacts to the request and writes the comment the worker will
// replace with the result; the comment also counts the run for the limits.
func (p *Planner) acknowledge(ctx context.Context, r *run.Run, e event.Event) error {
	var err error
	switch {
	case e.CommentID != 0 && e.CommentKind == "issue":
		err = p.API.React(ctx, "issue", e.CommentID, "eyes")
	case e.Kind == event.IssueLabeled:
		err = p.API.ReactIssue(ctx, e.Number, "eyes")
	}
	if err != nil && p.Log != nil {
		fmt.Fprintf(p.Log, "%s: reaction failed: %v\n", p.Repo, err)
	}
	text := fmt.Sprintf("🌱 Working on it for @%s with %s.", e.Sender.Login, describe(r.Settings))
	if r.Kind == run.KindFollowUp {
		text = fmt.Sprintf("🌱 Continuing the chat for @%s with %s.", e.Sender.Login, describe(r.Settings))
	}
	comment, err := p.API.CreateComment(ctx, r.Thread, text+"\n\n"+marker.Encode(marker.Marker{Kind: "ack", Run: r.ID, Chat: r.Chat}))
	if err != nil {
		return fmt.Errorf("acknowledging on #%d: %w", r.Thread, err)
	}
	r.Ack = comment.ID
	return nil
}

// doctor checks a repository's setup: the config (already parsed), the
// credentials of every agent it uses, the prompts, and the App's access
// (every call so far used its token).
func (p *Planner) doctor(ctx context.Context, s *state, result *Result) {
	p.note(result, "Config %s on %s: valid.", config.Path, s.base)
	agents := map[string]bool{config.Resolve(s.config.Defaults).Agent: true}
	for _, name := range s.config.TaskNames() {
		agents[s.config.TaskSettings(name).Agent] = true
	}
	if s.config.IssuesEnabled() {
		agents[s.config.IssueSettings().Agent] = true
	}
	for _, agent := range config.Agents {
		if !agents[agent] {
			continue
		}
		check := p.Checker.Check(ctx, agent)
		if check.OK {
			p.note(result, "%s: %s.", agent, check.Message)
		} else {
			result.Failures = append(result.Failures, agent+": "+check.Message)
		}
	}
	for _, name := range s.config.TaskNames() {
		if _, err := p.API.File(ctx, s.config.Tasks[name].Prompt, s.base); err != nil {
			result.Failures = append(result.Failures, fmt.Sprintf("task %s: prompt %s: %v", name, s.config.Tasks[name].Prompt, err))
		}
		schedule, _ := config.ParseSchedule(s.config.Tasks[name].Schedule)
		if schedule.Alias != "" {
			p.note(result, "Task %s: %s, at the slot `%s` (UTC).", name, schedule.Alias, schedule.Slot(p.Repo, name).Expression)
		}
	}
	p.note(result, "Issue runs: %s. Replies: %s. Trigger: %s.", onOff(s.config.IssuesEnabled()), onOff(s.config.RepliesEnabled()), s.config.TriggerPhrase())
}

// Describe is how runs name their settings: claude (opus, high).
func Describe(s config.Settings) string { return describe(s) }

func describe(s config.Settings) string {
	parts := []string{s.Agent}
	var details []string
	for _, value := range []string{s.Model, s.Effort} {
		if value != "" {
			details = append(details, value)
		}
	}
	if len(details) > 0 {
		parts = append(parts, "("+strings.Join(details, ", ")+")")
	}
	return strings.Join(parts, " ")
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
