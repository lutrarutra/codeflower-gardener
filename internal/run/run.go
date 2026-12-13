// Package run is what the planner decides for each piece of work and the
// worker carries out: which chat, what the agent starts from, where the
// result goes.
package run

import (
	"fmt"
	"regexp"
	"slices"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
)

// Kinds of run.
const (
	// KindTask starts a chat for a scheduled or dispatched task.
	KindTask = "task"
	// KindIssue starts a chat for an issue.
	KindIssue = "issue"
	// KindReply starts a chat for a gardener pull request whose own chat is
	// gone: it reads the pull request's discussion from files.
	KindReply = "reply"
	// KindFollowUp continues a chat with what was said since its last run.
	KindFollowUp = "followup"
)

// Run is one agent run.
type Run struct {
	ID string `json:"id"`
	// Repo is OWNER/NAME.
	Repo string `json:"repo"`
	Kind string `json:"kind"`
	// Chat is the chat the run starts or continues.
	Chat string `json:"chat"`
	// Task is the scheduled task (task runs, and runs on a task's PR).
	Task string `json:"task,omitempty"`
	// Issue is the issue the chat works on.
	Issue int `json:"issue,omitempty"`
	// PR is the pull request the run follows up on.
	PR int `json:"pr,omitempty"`
	// Base is the default branch.
	Base string `json:"base"`
	// Ref is the branch the agent starts from: the default branch, or the
	// pull request's branch.
	Ref string `json:"ref"`
	// Branch is the branch publish pushes to (always gardener/…).
	Branch   string          `json:"branch"`
	Settings config.Settings `json:"settings"`
	// Check is the task's check command (task runs).
	Check string `json:"check,omitempty"`
	// Output is pull-request or issue (task runs).
	Output string `json:"output,omitempty"`
	// Title is the title template (task runs) or the issue's title.
	Title string `json:"title,omitempty"`
	// Target is the open pull request's check output, skipped again.
	Target string `json:"target,omitempty"`
	// Declined are targets of pull requests people closed without merging.
	Declined []string `json:"declined,omitempty"`
	// Source is the repository's prompt: the task's, or issues.prompt.
	Source string `json:"source,omitempty"`
	// Files are the context files the agent reads, by name.
	Files map[string]string `json:"files,omitempty"`
	// Request is the request to quote in a reply's prompt; empty when the
	// agent should read request.md.
	Request string `json:"request,omitempty"`
	// Senders are who asked for the run (issue, reply and follow-up runs).
	Senders []string `json:"senders,omitempty"`
	// Ack is the comment publish replaces with the result; Acks are earlier
	// requests this run answers too (follow-ups asked for while the chat
	// was busy).
	Ack  int64   `json:"ack,omitempty"`
	Acks []int64 `json:"acks,omitempty"`
	// Thread is the issue or pull request the ack comment is on.
	Thread int `json:"thread,omitempty"`
	// Concurrent caps the repository's runs going on at once (0: no cap
	// but the machine's).
	Concurrent int `json:"concurrent,omitempty"`
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Validate checks the fields the worker relies on.
func (r Run) Validate() error {
	if !idPattern.MatchString(r.ID) || !idPattern.MatchString(r.Chat) {
		return fmt.Errorf("run %q of chat %q: bad id", r.ID, r.Chat)
	}
	if r.Repo == "" || r.Base == "" || r.Ref == "" || r.Branch == "" {
		return fmt.Errorf("run %s lacks its repository, base, ref or branch", r.ID)
	}
	return nil
}

// Sender is who asked first, or "".
func (r Run) Sender() string {
	if len(r.Senders) == 0 {
		return ""
	}
	return r.Senders[0]
}

// Merge folds a later follow-up on the same chat into this one: the chat
// will read everything said since its last run anyway, so one run answers
// both. The later run's acknowledgement becomes the one answered, and this
// run's is listed among the others.
func (r *Run) Merge(later Run) {
	if r.Ack != 0 {
		r.Acks = append(r.Acks, r.Ack)
	}
	r.Acks = append(r.Acks, later.Acks...)
	r.Ack, r.Thread, r.ID = later.Ack, later.Thread, later.ID
	for _, sender := range later.Senders {
		if !slices.Contains(r.Senders, sender) {
			r.Senders = append(r.Senders, sender)
		}
	}
	if later.PR != 0 {
		r.PR, r.Ref, r.Branch = later.PR, later.Ref, later.Branch
	}
	r.Settings = later.Settings
}
