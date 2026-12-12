// Package agentrun is the agent job: it runs a task's check, then the agent in
// the code flower sandbox (`codeflower task`), and collects what it changed.
// It never holds a GitHub token that can write; the publish job pushes.
package agentrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/prompt"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// CheckResult is the outcome of a task's check (check.json).
type CheckResult struct {
	Skip   bool   `json:"skip"`
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Status is the agent job's outcome (status.json), which publish reads.
type Status struct {
	// Skipped is set when the check found nothing to do.
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Exit is `codeflower task`'s exit status: 0 done, 2 not done, 3 not
	// signed in, 130 interrupted or timed out, 1 other errors.
	Exit int `json:"exit"`
	// Base is the commit the agent started from.
	Base   string `json:"base,omitempty"`
	Target string `json:"target,omitempty"`
	// Changed is set when the patch is not empty.
	Changed bool `json:"changed"`
	// Files are the changed paths.
	Files []string `json:"files,omitempty"`
}

// AgentResult is what the agent wrote to result.json.
type AgentResult struct {
	Title   string `json:"title"`
	Changes *bool  `json:"changes"`
}

// Files in the result folder.
const (
	CheckFile   = "check.json"
	StatusFile  = "status.json"
	PatchFile   = "changes.patch"
	SummaryFile = "summary.md"
	ResultFile  = "result.json"
	TaskFile    = "task-result.json"
)

// Check runs a task's check command in the repository. Empty output skips the
// run; otherwise the last line is the target, which is skipped when an open
// pull request already proposes it or people declined it.
func Check(ctx context.Context, planDir, id, repo, resultDir string, log io.Writer) (CheckResult, error) {
	r, err := run.Read(planDir, id)
	if err != nil {
		return CheckResult{}, err
	}
	result := CheckResult{}
	if r.Check != "" {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		command := exec.CommandContext(ctx, "bash", "-eo", "pipefail", "-c", r.Check)
		command.Dir = repo
		var stdout bytes.Buffer
		command.Stdout = io.MultiWriter(&stdout, log)
		command.Stderr = log
		if err := command.Run(); err != nil {
			return result, fmt.Errorf("check `%s` failed: %w", r.Check, err)
		}
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		result.Target = strings.TrimSpace(lines[len(lines)-1])
		switch {
		case result.Target == "":
			result.Skip, result.Reason = true, "the check found nothing to do"
		case result.Target == r.Target:
			result.Skip, result.Reason = true, fmt.Sprintf("the open pull request already proposes %s", result.Target)
		case slices.Contains(r.Declined, result.Target):
			result.Skip, result.Reason = true, fmt.Sprintf("%s was declined before (a closed pull request)", result.Target)
		}
	}
	if err := writeJSON(filepath.Join(resultDir, CheckFile), result); err != nil {
		return result, err
	}
	if result.Skip {
		return result, writeJSON(filepath.Join(resultDir, StatusFile), Status{Skipped: true, Reason: result.Reason, Target: result.Target})
	}
	return result, nil
}

// Options configure an agent run.
type Options struct {
	PlanDir, ID string
	// Repo is the checkout the agent works in.
	Repo string
	// Work is a scratch folder (codeflower's config and project, the prompt).
	Work string
	// ResultDir receives the result files.
	ResultDir string
	// Codeflower is the codeflower command.
	Codeflower string
	// Engine is the container engine (docker).
	Engine  string
	Checker *preflight.Checker
	Stdout  io.Writer
	Stderr  io.Writer
}

// Agent runs the agent and collects its result. An error means the gardener
// itself failed; the agent's own outcome is in status.json.
func Agent(ctx context.Context, o Options) (Status, error) {
	r, err := run.Read(o.PlanDir, o.ID)
	if err != nil {
		return Status{}, err
	}
	var check CheckResult
	_ = readJSON(filepath.Join(o.ResultDir, CheckFile), &check)
	status := Status{Target: check.Target}
	if check.Skip {
		status.Skipped, status.Reason = true, check.Reason
		return status, writeJSON(filepath.Join(o.ResultDir, StatusFile), status)
	}
	if status.Base, err = git(ctx, o.Repo, "rev-parse", "HEAD"); err != nil {
		return status, err
	}

	contextDir := run.ContextDirectory(o.PlanDir, r.ID)
	sourceText, _ := os.ReadFile(filepath.Join(run.Directory(o.PlanDir, r.ID), "prompt.md"))
	data := prompt.Data{
		Repo:     "/data/code/" + filepath.Base(o.Repo),
		Output:   "/data/output/" + prompt.OutputFolder,
		Context:  "/data/input/" + prompt.ContextFolder,
		Checkout: r.Ref, Base: r.Base, Setup: r.Settings.Setup,
	}
	switch r.Kind {
	case run.KindTask:
		data.Task, data.TaskPrompt, data.Target = r.Task, string(sourceText), check.Target
	case run.KindIssue:
		data.Issue, data.IssueTitle, data.Extra = r.Issue, r.Title, string(sourceText)
	case run.KindReply:
		data.PR, data.Sender, data.Request = r.PR, r.Sender, r.Request
		data.HasTask = exists(filepath.Join(contextDir, "task.md"))
		data.HasIssue = exists(filepath.Join(contextDir, "issue.md"))
	}
	text, err := prompt.Compose(r.Kind, data)
	if err != nil {
		return status, err
	}

	// codeflower's mounts are named after their folders: /data/output/gardener
	// and /data/input/context.
	output := filepath.Join(o.Work, prompt.OutputFolder)
	input := filepath.Join(o.Work, "input", prompt.ContextFolder)
	configDir := filepath.Join(o.Work, "config")
	for _, directory := range []string{output, configDir, filepath.Dir(input)} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return status, err
		}
	}
	if err := copyDir(contextDir, input); err != nil {
		return status, err
	}
	promptFile := filepath.Join(o.Work, "prompt.md")
	if err := os.WriteFile(promptFile, []byte(text), 0o600); err != nil {
		return status, err
	}
	credential, _, found := o.Checker.Choose(r.Settings.Agent)
	if !found {
		return status, fmt.Errorf("no credential for %s (the plan job checked it; was the secret passed to this step?)", r.Settings.Agent)
	}
	appConfig := fmt.Sprintf("# Written by codeflower-gardener for one run.\nagents:\n  %s:\n    api_key_env: %s\n", r.Settings.Agent, credential.Variable)
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(appConfig), 0o600); err != nil {
		return status, err
	}
	args := TaskArgs(r.Settings, o, input, output, promptFile)
	if !r.Settings.OpenNetwork() {
		allowlist := filepath.Join(o.Work, "allowed-hosts.txt")
		if err := os.WriteFile(allowlist, []byte(Allowlist(r.Settings.Network)), 0o600); err != nil {
			return status, err
		}
		args = append(args, "--isolate-network", "--allowlist", allowlist)
	}

	fmt.Fprintf(o.Stderr, "codeflower %s\n", strings.Join(args, " "))
	command := exec.CommandContext(ctx, o.Codeflower, args...)
	command.Dir = o.Work
	command.Stdin = nil
	command.Stdout, command.Stderr = o.Stdout, o.Stderr
	command.Env = append(os.Environ(), "CODEFLOWER_CONFIG="+configDir)
	err = command.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		status.Exit = exit.ExitCode()
	default:
		return status, fmt.Errorf("running codeflower: %w", err)
	}

	if err := collect(ctx, o, output, &status); err != nil {
		return status, err
	}
	return status, writeJSON(filepath.Join(o.ResultDir, StatusFile), status)
}

// TaskArgs are `codeflower task`'s arguments for a run.
func TaskArgs(s config.Settings, o Options, input, output, promptFile string) []string {
	engine := o.Engine
	if engine == "" {
		engine = "docker"
	}
	args := []string{"task",
		"--engine", engine,
		"--state", filepath.Join(o.Work, "project"),
		"--agent", s.Agent,
		"--code", o.Repo,
		"--input", input,
		"--output", output,
		"--skip-report",
		"--jobs", "off",
		"--output-mode", "raw",
		"--max-rounds", strconv.Itoa(s.MaxRounds),
		"--prompt", promptFile,
	}
	if s.Timeout > 0 {
		args = append(args, "--timeout", time.Duration(s.Timeout).String())
	}
	if s.Model != "" {
		args = append(args, "--model", s.Model)
	}
	if s.Effort != "" {
		args = append(args, "--effort", s.Effort)
	}
	keys := make([]string, 0, len(s.Options))
	for key := range s.Options {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		args = append(args, "--option", key+"="+s.Options[key])
	}
	return args
}

// DefaultHosts are the package sources an isolated sandbox may reach besides
// its agent's services: codeflower's presets and the registries of common
// languages.
var DefaultHosts = []string{
	"@conda", "@pypi", "@npm", "@github",
	"nodejs.org",
	"proxy.golang.org", "sum.golang.org", "go.dev", "dl.google.com",
	"crates.io", "index.crates.io", "static.crates.io", "static.rust-lang.org",
	"repo.maven.apache.org", "repo1.maven.org", "plugins.gradle.org", "services.gradle.org",
	"rubygems.org", "index.rubygems.org",
}

// Allowlist is the allowlist file: the default hosts and the config's.
func Allowlist(extra []string) string {
	var b strings.Builder
	b.WriteString("# Written by codeflower-gardener: package sources, then the config's network hosts.\n")
	seen := map[string]bool{}
	for _, host := range append(slices.Clone(DefaultHosts), extra...) {
		if host == "open" || seen[host] {
			continue
		}
		seen[host] = true
		b.WriteString(host + "\n")
	}
	return b.String()
}

// collect writes the patch of everything the agent changed since the base
// commit (committed or not), its summary, and codeflower's task result.
func collect(ctx context.Context, o Options, output string, status *Status) error {
	if _, err := git(ctx, o.Repo, "add", "-A"); err != nil {
		return err
	}
	patch, err := gitBytes(ctx, o.Repo, "diff", "--cached", "--binary", status.Base)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(o.ResultDir, PatchFile), patch, 0o644); err != nil {
		return err
	}
	status.Changed = len(bytes.TrimSpace(patch)) > 0
	if names, err := git(ctx, o.Repo, "diff", "--cached", "--name-only", status.Base); err == nil && names != "" {
		status.Files = strings.Split(names, "\n")
	}
	for _, name := range []string{SummaryFile, ResultFile} {
		if data, err := os.ReadFile(filepath.Join(output, name)); err == nil {
			if err := os.WriteFile(filepath.Join(o.ResultDir, name), data, 0o644); err != nil {
				return err
			}
		}
	}
	results, _ := filepath.Glob(filepath.Join(o.Work, "project", "tasks", "*", "attempts", "*", "result.json"))
	if len(results) > 0 {
		slices.Sort(results)
		if data, err := os.ReadFile(results[len(results)-1]); err == nil {
			_ = os.WriteFile(filepath.Join(o.ResultDir, TaskFile), data, 0o644)
		}
	}
	return nil
}

func git(ctx context.Context, directory string, args ...string) (string, error) {
	out, err := gitBytes(ctx, directory, args...)
	return strings.TrimSpace(string(out)), err
}

func gitBytes(ctx context.Context, directory string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-c", "core.quotepath=off"}, args...)...)
	command.Dir = directory
	var stderr bytes.Buffer
	command.Stderr = &stderr
	out, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func copyDir(from, to string) error {
	return filepath.WalkDir(from, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(from, path)
		target := filepath.Join(to, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func readJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// ReadStatus reads a result folder's status.json.
func ReadStatus(resultDir string) (Status, error) {
	var status Status
	err := readJSON(filepath.Join(resultDir, StatusFile), &status)
	return status, err
}

// ReadAgentResult reads the agent's result.json, if it wrote one.
func ReadAgentResult(resultDir string) AgentResult {
	var result AgentResult
	_ = readJSON(filepath.Join(resultDir, ResultFile), &result)
	return result
}
