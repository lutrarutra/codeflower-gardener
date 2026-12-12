// Package run is the record the plan job writes for each run and the agent and
// publish jobs read: what to check out, how the agent works, where the result
// goes.
package run

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
)

// Kinds of run.
const (
	KindTask  = "task"
	KindIssue = "issue"
	KindReply = "reply"
)

// Run is one agent run.
type Run struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Task is the scheduled task (task runs, and replies on a task's PR).
	Task string `json:"task,omitempty"`
	// Issue is the issue the run works on (issue runs, and replies on an
	// issue's PR).
	Issue int `json:"issue,omitempty"`
	// PR is the pull request a reply answers.
	PR int `json:"pr,omitempty"`
	// Ref is what the agent job checks out: the default branch, or the PR's
	// head branch.
	Ref string `json:"ref"`
	// HeadSHA is the PR head a reply starts from; publish refuses to push if
	// the branch moved meanwhile.
	HeadSHA string `json:"head_sha,omitempty"`
	// Base is the default branch.
	Base string `json:"base"`
	// Branch is the branch publish pushes to.
	Branch   string          `json:"branch"`
	Settings config.Settings `json:"settings"`
	// Check is the task's check command (task runs).
	Check string `json:"check,omitempty"`
	// Output is pull-request or issue (task runs).
	Output string `json:"output,omitempty"`
	// Title is the title template (task runs) or the issue's title.
	Title string `json:"title,omitempty"`
	// Target is the PR's recorded check output (to skip a target already
	// proposed), and in the agent job the check's output.
	Target string `json:"target,omitempty"`
	// Declined are targets of pull requests people closed without merging;
	// the agent job skips them.
	Declined []string `json:"declined,omitempty"`
	// Request is the request to quote in a reply's prompt; empty when the
	// agent should read request.md (long requests, reviews with diff comments).
	Request string `json:"request,omitempty"`
	// Sender is who started the run (issue and reply runs).
	Sender string `json:"sender,omitempty"`
	// Ack is the comment that answers the request; publish replaces its text
	// with the result.
	Ack int64 `json:"ack,omitempty"`
	// Thread is the issue or PR the ack comment is on.
	Thread int `json:"thread,omitempty"`
	// RunURL is the workflow run's page.
	RunURL string `json:"run_url,omitempty"`
}

// Matrix is the part of a run the workflow's job matrix carries.
type Matrix struct {
	ID  string `json:"id"`
	Ref string `json:"ref"`
	// Lock serialises runs on the same task, issue or pull request.
	Lock  string `json:"lock"`
	Check bool   `json:"check"`
}

// Lock is the concurrency key of a run: its task, or its thread.
func (r Run) Lock() string {
	switch {
	case r.Kind == KindTask:
		return "task-" + r.Task
	case r.PR > 0:
		return fmt.Sprintf("pr-%d", r.PR)
	default:
		return fmt.Sprintf("issue-%d", r.Issue)
	}
}

var idPattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// Validate checks the fields later jobs rely on.
func (r Run) Validate() error {
	if !idPattern.MatchString(r.ID) {
		return fmt.Errorf("run id %q", r.ID)
	}
	if r.Ref == "" || r.Base == "" || r.Branch == "" {
		return fmt.Errorf("run %s lacks ref, base or branch", r.ID)
	}
	return nil
}

// Directory is a run's folder inside the plan's folder.
func Directory(root, id string) string { return filepath.Join(root, id) }

// ContextDirectory holds the files the agent reads (mounted read-only).
func ContextDirectory(root, id string) string { return filepath.Join(root, id, "context") }

// Write saves a run as run.json in its folder.
func Write(root string, r Run) error {
	if err := r.Validate(); err != nil {
		return err
	}
	directory := Directory(root, r.ID)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(directory, "run.json"), append(data, '\n'), 0o644)
}

// Read loads a run's run.json.
func Read(root, id string) (Run, error) {
	var r Run
	if !idPattern.MatchString(id) {
		return r, fmt.Errorf("run id %q", id)
	}
	data, err := os.ReadFile(filepath.Join(Directory(root, id), "run.json"))
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("run.json of %s: %w", id, err)
	}
	return r, r.Validate()
}
