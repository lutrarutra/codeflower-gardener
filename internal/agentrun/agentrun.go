// Package agentrun runs the agent of a chat in the code flower sandbox:
// `codeflower task` for a chat's first run, `codeflower task --continue` for
// the next ones, which resume the same session. It also runs a task's check
// command, in a container, before any agent starts. It holds no GitHub
// credentials; the worker pushes.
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
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// CheckResult is the outcome of a task's check.
type CheckResult struct {
	Skip   bool   `json:"skip"`
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Status is a run's outcome (status.json), which publish reads.
type Status struct {
	// Skipped is set when the check found nothing to do.
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Exit is `codeflower task`'s exit status: 0 done, 2 not done, 3 not
	// signed in, 130 interrupted or timed out, 1 other errors.
	Exit int `json:"exit"`
	// Message is the task's own message when it failed.
	Message string `json:"message,omitempty"`
	// Base is the commit the agent started from.
	Base   string `json:"base,omitempty"`
	Target string `json:"target,omitempty"`
	// Changed is set when the patch is not empty.
	Changed bool `json:"changed"`
	// Files are the changed paths.
	Files []string `json:"files,omitempty"`
	// Refused says why the changes cannot be published (a git repository
	// made inside the clone).
	Refused string `json:"refused,omitempty"`
}

// AgentResult is what the agent wrote to result.json.
type AgentResult struct {
	Title   string `json:"title"`
	Changes *bool  `json:"changes"`
}

// Files in a run's result folder.
const (
	StatusFile  = "status.json"
	PatchFile   = "changes.patch"
	SummaryFile = "summary.md"
	ResultFile  = "result.json"
	TaskFile    = "task-result.json"
)

// TaskResult is what the gardener reads of codeflower's result.json.
type TaskResult struct {
	Status     string `json:"status"`
	Message    string `json:"message,omitempty"`
	SessionKey string `json:"sessionKey,omitempty"`
}

// LeaseMessage is part of codeflower's message when the chat's session is
// open in a window.
const LeaseMessage = "open on another worker"

// Runner runs agents and checks.
type Runner struct {
	// Codeflower is the codeflower command, Engine docker or podman.
	Codeflower string
	Engine     string
	// Secrets are the agents' API keys by variable (secrets.env, then the
	// environment); an agent without one uses the project's sign-in.
	Secrets func(name string) string
	// CheckImage is the image checks run in; found on the machine when
	// empty.
	CheckImage string
	// Endpoints are serve.yml's agents: what an agent's key is for, where it
	// is not the agent's one provider.
	Endpoints map[string]hostconfig.Endpoint
	// AgentsDir is where codeflower installs the agents (its agents_dir);
	// codeflower's default when empty.
	AgentsDir string
	// RunCheck replaces running a check in a container (tests).
	RunCheck func(ctx context.Context, directory, command string, out io.Writer) (string, error)
	// WrapUp is how long a stopping gardener lets codeflower wrap a run up
	// after interrupting it, before it asks codeflower to stop at once
	// (DefaultWrapUp when zero); StopWait is how long it then waits before
	// killing codeflower (DefaultStopWait when zero).
	WrapUp, StopWait time.Duration
}

// DefaultWrapUp and DefaultStopWait keep a stop under systemd's 90 s
// (TimeoutStopSec in the README's unit).
const (
	DefaultWrapUp   = 45 * time.Second
	DefaultStopWait = 30 * time.Second
)

func (x *Runner) engine() string {
	if x.Engine == "" {
		return "docker"
	}
	return x.Engine
}

// checkTimeout bounds a check command.
const checkTimeout = 20 * time.Minute

// Check runs a task's check command on the clone. Empty output skips the
// run; otherwise the last line is the target, which is skipped when an open
// pull request already proposes it or people declined it.
func (x *Runner) Check(ctx context.Context, r run.Run, folders chats.Folders, log io.Writer) (CheckResult, error) {
	result := CheckResult{}
	if r.Check == "" {
		return result, nil
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	runCheck := x.RunCheck
	if runCheck == nil {
		runCheck = x.checkInContainer
	}
	output, err := runCheck(ctx, folders.Code(), r.Check, log)
	if err != nil {
		return result, fmt.Errorf("check `%s` failed: %w", r.Check, err)
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	result.Target = strings.TrimSpace(lines[len(lines)-1])
	switch {
	case result.Target == "":
		result.Skip, result.Reason = true, "the check found nothing to do"
	case result.Target == r.Target:
		result.Skip, result.Reason = true, fmt.Sprintf("the open pull request already proposes %s", result.Target)
	case slices.Contains(r.Declined, result.Target):
		result.Skip, result.Reason = true, fmt.Sprintf("%s was declined before (a closed pull request)", result.Target)
	}
	return result, nil
}

// ImageRepository is the code flower sandbox's image.
const ImageRepository = "ghcr.io/lutrarutra/codeflower-sandbox"

// checkInContainer runs a check in the sandbox image, as this user, with the
// clone read-only and no credentials: the repository's command never runs
// on this machine itself.
func (x *Runner) checkInContainer(ctx context.Context, directory, command string, log io.Writer) (string, error) {
	image := x.CheckImage
	if image == "" {
		found, err := x.newestImage(ctx)
		if err != nil {
			return "", err
		}
		image = found
	}
	name := filepath.Base(directory)
	args := []string{"run", "--rm", "--init",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--env", "HOME=/tmp",
		"--volume", directory + ":/data/code/" + name + ":ro",
		"--workdir", "/data/code/" + name,
		"--entrypoint", "bash",
		image, "-eo", "pipefail", "-c", command,
	}
	execCommand := exec.CommandContext(ctx, x.engine(), args...)
	var stdout bytes.Buffer
	execCommand.Stdout = io.MultiWriter(&stdout, log)
	execCommand.Stderr = log
	if err := execCommand.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

// newestImage is the newest code flower sandbox image on the machine.
func (x *Runner) newestImage(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, x.engine(), "images", "--format", "{{.Repository}}:{{.Tag}}", ImageRepository).Output()
	if err != nil {
		return "", fmt.Errorf("listing %s's images: %w", x.engine(), err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasSuffix(line, ":<none>") {
			return line, nil
		}
	}
	return "", fmt.Errorf("no code flower sandbox image on this machine: run `codeflower pull --engine %s`, or set check_image in serve.yml", x.engine())
}

// Attempt is one run of a chat's agent.
type Attempt struct {
	Run     run.Run
	Folders chats.Folders
	// Project is the code flower project folder (--state).
	Project string
	// TaskFolder is the chat's task folder: set, the attempt continues it.
	TaskFolder string
	// Prompt is the task (first runs) or the follow-up; empty continues an
	// interrupted attempt without one.
	Prompt string
}

// Outcome is what an attempt did.
type Outcome struct {
	Exit       int
	TaskFolder string
	Result     TaskResult
}

// Agent runs one attempt of a chat's agent and writes its result folder:
// summary.md, result.json and task-result.json. An error means the gardener
// itself failed; the agent's outcome is in the Outcome.
func (x *Runner) Agent(ctx context.Context, a Attempt, resultDir string, log io.Writer) (Outcome, error) {
	outcome := Outcome{TaskFolder: a.TaskFolder}
	work := a.Folders.Work()
	configDir := filepath.Join(work, "codeflower")
	for _, directory := range []string{a.Folders.Output(), a.Folders.Context(), configDir, resultDir} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return outcome, err
		}
	}
	// What the agent writes this time, not what it wrote before.
	for _, name := range []string{SummaryFile, ResultFile} {
		if err := os.Remove(filepath.Join(a.Folders.Output(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return outcome, err
		}
	}
	settings := a.Run.Settings
	env := []string{"CODEFLOWER_CONFIG=" + configDir}
	agent := appAgent{}
	if endpoint, ok := x.Endpoints[settings.Agent]; ok {
		agent.Provider, agent.BaseURL, agent.Models = endpoint.Provider, endpoint.BaseURL, endpoint.Models
	}
	if credential, value, found := (&preflight.Checker{Getenv: x.secret, AgentEndpoints: x.Endpoints}).Choose(settings.Agent); found {
		agent.APIKeyEnv = credential.Variable
		env = append(env, credential.Variable+"="+value)
	}
	appConfig, configErr := appConfigFile(settings.Agent, agent, x.AgentsDir)
	if configErr != nil {
		return outcome, configErr
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), appConfig, 0o600); err != nil {
		return outcome, err
	}

	var args []string
	if a.TaskFolder != "" {
		args = ContinueArgs(settings, x.engine(), a.TaskFolder)
	} else {
		args = StartArgs(settings, x.engine(), a.Project, a.Folders)
		if settings.Isolated() {
			allowlist := filepath.Join(work, "allowed-hosts.txt")
			if err := os.WriteFile(allowlist, []byte(Allowlist(settings.Network)), 0o600); err != nil {
				return outcome, err
			}
			args = append(args, "--isolate-network", "--allowlist", allowlist)
		}
	}
	if a.Prompt != "" || a.TaskFolder == "" {
		promptFile := filepath.Join(work, "prompt.md")
		if err := os.WriteFile(promptFile, []byte(a.Prompt), 0o600); err != nil {
			return outcome, err
		}
		args = append(args, "--prompt", promptFile)
	}

	fmt.Fprintf(log, "$ codeflower %s\n", strings.Join(args, " "))
	started := time.Now()
	command := exec.CommandContext(ctx, x.Codeflower, args...)
	command.Dir = work
	command.Stdin = nil
	var stderr tail
	command.Stdout, command.Stderr = log, io.MultiWriter(log, &stderr)
	command.Env = append(environment(), env...)
	// Stopping the gardener interrupts codeflower as Ctrl-C would: the agent
	// wraps up and codeflower records the attempt as interrupted. If that
	// takes longer than WrapUp, SIGTERM makes codeflower stop the sandbox at
	// once. Only a codeflower that ignores both is killed, which would leave
	// its container running.
	wrapUp, stopWait := durationOr(x.WrapUp, DefaultWrapUp), durationOr(x.StopWait, DefaultStopWait)
	exited := make(chan struct{})
	defer close(exited)
	command.Cancel = func() error {
		go func() {
			select {
			case <-exited:
			case <-time.After(wrapUp):
				fmt.Fprintf(log, "=== still wrapping up after %s: stopping the sandbox\n", wrapUp)
				_ = command.Process.Signal(syscall.SIGTERM)
			}
		}()
		return command.Process.Signal(os.Interrupt)
	}
	command.WaitDelay = wrapUp + stopWait
	err := command.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		outcome.Exit = exit.ExitCode()
		if outcome.Exit < 0 { // killed by a signal: interrupted
			outcome.Exit = 130
		}
	default:
		return outcome, fmt.Errorf("running codeflower: %w", err)
	}

	if outcome.TaskFolder == "" {
		outcome.TaskFolder = findTaskFolder(a.Project, a.Folders.Output(), started)
	}
	for _, name := range []string{SummaryFile, ResultFile} {
		data, err := readRegular(filepath.Join(a.Folders.Output(), name))
		if err == nil {
			if err := os.WriteFile(filepath.Join(resultDir, name), data, 0o600); err != nil {
				return outcome, err
			}
		}
	}
	if outcome.TaskFolder != "" {
		if path := latestResult(outcome.TaskFolder); path != "" {
			if data, err := os.ReadFile(path); err == nil {
				_ = os.WriteFile(filepath.Join(resultDir, TaskFile), data, 0o600)
				_ = json.Unmarshal(data, &outcome.Result)
			}
		}
	}
	// A codeflower that failed before its task wrote a result says why on
	// its standard error.
	if outcome.Exit != 0 && outcome.Result.Message == "" {
		outcome.Result.Message = stderr.lastError()
	}
	return outcome, nil
}

func (x *Runner) secret(name string) string {
	if x.Secrets == nil {
		return ""
	}
	return x.Secrets(name)
}

// InstallAgents installs the agents with codeflower (codeflower agents
// install), into AgentsDir, so a repository's first run does not wait for
// its agent's download, and a failure shows before then. With no agents it
// does nothing.
func (x *Runner) InstallAgents(ctx context.Context, agents []string, out io.Writer) error {
	if len(agents) == 0 {
		return nil
	}
	configDir, err := os.MkdirTemp("", "codeflower-gardener-agents-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(configDir)
	data, err := yaml.Marshal(appConfig{AgentsDir: x.AgentsDir})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), data, 0o600); err != nil {
		return err
	}
	args := append([]string{"agents", "install", "--engine", x.engine()}, agents...)
	command := exec.CommandContext(ctx, x.Codeflower, args...)
	command.Stdin = nil
	var stderr tail
	command.Stdout, command.Stderr = out, io.MultiWriter(out, &stderr)
	command.Env = append(environment(), "CODEFLOWER_CONFIG="+configDir)
	if err := command.Run(); err != nil {
		if len(bytes.TrimSpace(stderr.data)) > 0 {
			return fmt.Errorf("codeflower %s: %s", strings.Join(args, " "), stderr.lastError())
		}
		return fmt.Errorf("codeflower %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// appAgent is the run's agent in code flower's config.
type appAgent struct {
	APIKeyEnv string   `yaml:"api_key_env,omitempty"`
	Provider  string   `yaml:"provider,omitempty"`
	BaseURL   string   `yaml:"base_url,omitempty"`
	Models    []string `yaml:"models,omitempty"`
}

// appConfig is the part of code flower's config the gardener writes.
type appConfig struct {
	AgentsDir     string              `yaml:"agents_dir,omitempty"`
	InstallAgents []string            `yaml:"install_agents,omitempty,flow"`
	Agents        map[string]appAgent `yaml:"agents,omitempty"`
}

// appConfigFile is the config.yaml codeflower reads for a run: the run's
// agent to install, where agents are installed, and the agent's key variable
// and what it is for, when there is either.
func appConfigFile(name string, agent appAgent, agentsDir string) ([]byte, error) {
	config := appConfig{AgentsDir: agentsDir, InstallAgents: []string{name}}
	if agent.APIKeyEnv != "" || agent.Provider != "" || agent.BaseURL != "" {
		config.Agents = map[string]appAgent{name: agent}
	}
	data, err := yaml.Marshal(config)
	if err != nil {
		return nil, err
	}
	return append([]byte("# Written by codeflower-gardener for its runs.\n"), data...), nil
}

// environment is the gardener's environment without the agents'
// credentials: each run gets only its own agent's.
func environment() []string {
	drop := map[string]bool{}
	for _, name := range preflight.Variables() {
		drop[name] = true
	}
	var kept []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !drop[name] && name != "CODEFLOWER_CONFIG" {
			kept = append(kept, entry)
		}
	}
	return kept
}

// readRegular reads a file the agent wrote, refusing links: the output
// folder is the agent's, and a link there could point anywhere on this
// machine.
func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > 1<<20 {
		return nil, fmt.Errorf("%s is larger than 1 MB", path)
	}
	return os.ReadFile(path)
}

// StartArgs are `codeflower task`'s arguments for a chat's first run.
func StartArgs(s config.Settings, engine, project string, folders chats.Folders) []string {
	args := []string{"task",
		"--engine", engine,
		"--state", project,
		"--agent", s.Agent,
		"--code", folders.Code(),
		"--input", folders.Context(),
		"--output", folders.Output(),
		"--skip-report",
		"--jobs", "off",
		"--output-mode", "raw",
	}
	return append(args, runArgs(s)...)
}

// ContinueArgs are `codeflower task --continue`'s arguments: the task keeps
// its project, agent, folders and network.
func ContinueArgs(s config.Settings, engine, taskFolder string) []string {
	args := []string{"task", "--continue", taskFolder,
		"--engine", engine,
		"--jobs", "off",
		"--output-mode", "raw",
	}
	return append(args, runArgs(s)...)
}

func runArgs(s config.Settings) []string {
	args := []string{"--max-rounds", strconv.Itoa(max(s.MaxRounds, 1))}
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

// findTaskFolder is the task a first run started: the project's task whose
// output folder is the chat's, the newest if there are several.
func findTaskFolder(project, output string, since time.Time) string {
	paths, _ := filepath.Glob(filepath.Join(project, "tasks", "*", "task.json"))
	var best string
	var bestTime time.Time
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var task struct {
			Mounts []struct {
				Source string `json:"source"`
			} `json:"mounts"`
		}
		if json.Unmarshal(data, &task) != nil {
			continue
		}
		mine := slices.ContainsFunc(task.Mounts, func(m struct {
			Source string `json:"source"`
		}) bool {
			return filepath.Clean(m.Source) == filepath.Clean(output)
		})
		if !mine {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if best == "" || info.ModTime().After(bestTime) {
			best, bestTime = filepath.Dir(path), info.ModTime()
		}
	}
	return best
}

// latestResult is the result.json of a task's latest attempt.
func latestResult(taskFolder string) string {
	paths, _ := filepath.Glob(filepath.Join(taskFolder, "attempts", "*", "result.json"))
	best, bestAttempt := "", -1
	for _, path := range paths {
		attempt, err := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		if err == nil && attempt > bestAttempt {
			best, bestAttempt = path, attempt
		}
	}
	return best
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
		if seen[host] {
			continue
		}
		seen[host] = true
		b.WriteString(host + "\n")
	}
	return b.String()
}

func durationOr(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

// tail keeps the end of what is written to it.
type tail struct{ data []byte }

const tailSize = 8 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if len(t.data) > tailSize {
		t.data = t.data[len(t.data)-tailSize:]
	}
	return len(p), nil
}

// lastError is codeflower's last error line ("codeflower: …", without the
// prefix), or else the last line written.
func (t *tail) lastError() string {
	lines := strings.Split(strings.TrimSpace(string(t.data)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(lines[i]), "codeflower: "); ok {
			return rest
		}
	}
	return strings.TrimSpace(lines[len(lines)-1])
}

// WriteJSON writes a JSON file.
func WriteJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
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
