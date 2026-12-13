// Package event reads the GitHub webhook events the gardener acts on, and
// stands for the ones it makes itself (a task's schedule, a dispatch).
package event

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
)

// Kinds of event the gardener acts on.
const (
	Schedule      = "schedule"
	Dispatch      = "dispatch"
	IssueLabeled  = "issue-labeled"
	IssueComment  = "issue-comment"
	PRComment     = "pr-comment"
	PRReview      = "pr-review"
	Unsupported   = "unsupported"
	DoctorTask    = "doctor"
	reviewChanges = "changes_requested"
)

// Event is what the gardener needs from a payload.
type Event struct {
	Kind string
	// Repo is the repository, OWNER/NAME.
	Repo   string
	Sender github.User
	// Number is the issue's or pull request's number.
	Number int
	// Label is the label added (IssueLabeled).
	Label string
	// CommentID is the comment (or review) that asks; CommentKind is issue
	// for conversation comments, review for reviews.
	CommentID   int64
	CommentKind string
	// Body is the comment's or review's text.
	Body string
	// ReviewState is a review's state (approved, changes_requested, commented).
	ReviewState string
	// Task is the task named in a dispatch.
	Task string
	// Since is, for a schedule, when the gardener last looked: tasks due
	// after it and up to now run.
	Since time.Time
}

type payload struct {
	Action     string      `json:"action"`
	Sender     github.User `json:"sender"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Label *struct {
		Name string `json:"name"`
	} `json:"label"`
	Issue *struct {
		Number      int  `json:"number"`
		PullRequest *any `json:"pull_request"`
	} `json:"issue"`
	PullRequest *struct {
		Number int `json:"number"`
	} `json:"pull_request"`
	Comment *struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
	} `json:"comment"`
	Review *struct {
		ID    int64  `json:"id"`
		Body  string `json:"body"`
		State string `json:"state"`
	} `json:"review"`
}

// Parse reads a webhook's payload; name is its X-GitHub-Event header.
func Parse(name string, data []byte) (Event, error) {
	var p payload
	if err := json.Unmarshal(data, &p); err != nil {
		return Event{}, fmt.Errorf("event payload: %w", err)
	}
	e := Event{Kind: Unsupported, Sender: p.Sender}
	if p.Repository != nil {
		e.Repo = p.Repository.FullName
	}
	switch name {
	case "issues":
		if p.Action == "labeled" && p.Issue != nil && p.Label != nil && p.Issue.PullRequest == nil {
			e.Kind, e.Number, e.Label = IssueLabeled, p.Issue.Number, p.Label.Name
		}
	case "issue_comment":
		if p.Action == "created" && p.Issue != nil && p.Comment != nil {
			e.Kind = IssueComment
			if p.Issue.PullRequest != nil {
				e.Kind = PRComment
			}
			e.Number, e.CommentID, e.CommentKind, e.Body = p.Issue.Number, p.Comment.ID, "issue", p.Comment.Body
		}
	case "pull_request_review":
		if p.Action == "submitted" && p.PullRequest != nil && p.Review != nil {
			e.Kind, e.Number = PRReview, p.PullRequest.Number
			e.CommentID, e.CommentKind, e.Body, e.ReviewState = p.Review.ID, "review", p.Review.Body, strings.ToLower(p.Review.State)
		}
	}
	return e, nil
}

// Scheduled is the event of a repository's schedule coming round: the tasks
// due since the gardener last looked.
func Scheduled(repo string, since time.Time) Event {
	return Event{Kind: Schedule, Repo: repo, Since: since}
}

// Dispatched is the event of someone on the gardener's machine running a task
// (or doctor) by hand.
func Dispatched(repo, task string) Event {
	return Event{Kind: Dispatch, Repo: repo, Task: strings.TrimSpace(task)}
}

// Mentions reports whether a text mentions the trigger phrase as a whole word
// (so @codeflower-gardener does not match @codeflower-gardener-x), outside
// quoted lines.
func Mentions(text, trigger string) bool {
	if trigger == "" {
		return false
	}
	pattern := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])` + regexp.QuoteMeta(trigger) + `($|[^A-Za-z0-9_-])`)
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), ">") {
			continue
		}
		if pattern.MatchString(line) {
			return true
		}
	}
	return false
}

// ChangesRequested reports whether a review asks for changes.
func (e Event) ChangesRequested() bool { return e.ReviewState == reviewChanges }
