// Package config reads .github/codeflower-gardener.yml: the run settings, who
// may start runs, the limits, the scheduled tasks, and the issue and PR-reply
// sections.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Path is where the config lives in a repository.
const Path = ".github/codeflower-gardener.yml"

// Agents are the agents a run may use. OpenCode's key is for the provider
// serve.yml names (agents.opencode), else it uses the project's sign-in.
// Antigravity's sign-in is likely against Google's terms here
// (preflight.SignInTerms): a Gemini API key is not. Copilot's key is a
// GitHub token, or for the provider or endpoint serve.yml names. Pi's is
// for the provider or endpoint serve.yml names, else it uses the project's
// sign-in (a key or an account added with pi's /login).
var Agents = []string{"claude", "codex", "dsh", "opencode", "antigravity", "copilot", "pi"}

// Permissions are the repository roles access may require, lowest first.
// Read is left out: on a public repository everyone has it.
var Permissions = []string{"triage", "write", "maintain", "admin"}

// Outputs are what a scheduled task may produce.
var Outputs = []string{"pull-request", "issue"}

// DefaultTrigger is the mention that starts issue and reply runs.
const DefaultTrigger = "@codeflower-gardener"

// DefaultLabel is the issue label that starts an issue run.
const DefaultLabel = "gardener"

// Settings are how a run works. Every section may set any of them; unset
// fields fall back to the next layer (see Resolve).
type Settings struct {
	Agent     string            `yaml:"agent,omitempty" json:"agent,omitempty"`
	Model     string            `yaml:"model,omitempty" json:"model,omitempty"`
	Effort    string            `yaml:"effort,omitempty" json:"effort,omitempty"`
	MaxRounds int               `yaml:"max_rounds,omitempty" json:"max_rounds,omitempty"`
	Timeout   Duration          `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Options   map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
	// Setup is a hint for the agent: the command that installs the repo's
	// dependencies. The agent sets up the toolchain itself either way.
	Setup string `yaml:"setup,omitempty" json:"setup,omitempty"`
	// IsolateNetwork limits the sandbox's network to the agent's provider,
	// the package sources and Network (codeflower's --isolate-network, which
	// needs Linux). Off unless set: the network is open, as in codeflower.
	IsolateNetwork *bool `yaml:"isolate_network,omitempty" json:"isolate_network,omitempty"`
	// Network adds hosts to an isolated sandbox's allowlist.
	Network []string `yaml:"network,omitempty" json:"network,omitempty"`
}

// Isolated reports whether the settings isolate the sandbox's network.
func (s Settings) Isolated() bool {
	return s.IsolateNetwork != nil && *s.IsolateNetwork
}

// Access says who may start issue and reply runs.
type Access struct {
	// Permission is the lowest repository role allowed (default write).
	Permission string `yaml:"permission,omitempty" json:"permission,omitempty"`
	// Users, when set, are the only logins allowed (who still need Permission).
	Users []string `yaml:"users,omitempty" json:"users,omitempty"`
}

// Limits cap how many issue and reply runs start.
type Limits struct {
	// RunsPerDay counts the runs of the whole repository in the last 24 hours.
	RunsPerDay int `yaml:"runs_per_day,omitempty" json:"runs_per_day,omitempty"`
	// RunsPerThread counts the runs on one issue or pull request.
	RunsPerThread int `yaml:"runs_per_thread,omitempty" json:"runs_per_thread,omitempty"`
	// Concurrent is how many of the repository's runs go on at once on the
	// gardener's machine (default: as many as the machine allows).
	Concurrent int `yaml:"concurrent,omitempty" json:"concurrent,omitempty"`
}

// Task is a scheduled task.
type Task struct {
	Settings `yaml:",inline"`
	// Schedule is daily, weekly, monthly or a five-field cron expression (UTC).
	Schedule string `yaml:"schedule"`
	// Prompt is the path of the task's Markdown prompt in the repository.
	Prompt string `yaml:"prompt"`
	// Check is a command run before the agent; empty output skips the run,
	// other output is the run's target ({{target}} in the prompt and title).
	Check string `yaml:"check,omitempty"`
	// Output is pull-request (default) or issue.
	Output string `yaml:"output,omitempty"`
	// Title is the PR or issue title; {{target}} is replaced.
	Title string `yaml:"title,omitempty"`
}

// Issues configures issue runs.
type Issues struct {
	Settings `yaml:",inline"`
	Enabled  bool    `yaml:"enabled"`
	Label    string  `yaml:"label,omitempty"`
	Prompt   string  `yaml:"prompt,omitempty"`
	Access   *Access `yaml:"access,omitempty"`
}

// Replies configures runs started by comments and reviews on the gardener's
// pull requests. Agent and model come from the pull request; effort may differ.
type Replies struct {
	Settings `yaml:",inline"`
	Enabled  *bool   `yaml:"enabled,omitempty"`
	Access   *Access `yaml:"access,omitempty"`
}

// Config is the whole file.
type Config struct {
	Version  int              `yaml:"version"`
	Defaults Settings         `yaml:"defaults,omitempty"`
	Access   Access           `yaml:"access,omitempty"`
	Limits   Limits           `yaml:"limits,omitempty"`
	Trigger  string           `yaml:"trigger,omitempty"`
	Tasks    map[string]*Task `yaml:"tasks,omitempty"`
	Issues   *Issues          `yaml:"issues,omitempty"`
	Replies  *Replies         `yaml:"replies,omitempty"`
}

// Duration is a time.Duration written like 90m or 1h30m.
type Duration time.Duration

func (d Duration) String() string { return time.Duration(d).String() }

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	value, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a duration like 90m or 1h30m", node.Line, node.Value)
	}
	*d = Duration(value)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Duration(d).String() + `"`), nil
}

func (d *Duration) UnmarshalJSON(data []byte) error {
	value, err := time.ParseDuration(strings.Trim(string(data), `"`))
	if err != nil {
		return err
	}
	*d = Duration(value)
	return nil
}

// Built-in defaults under the file's own.
var builtin = Settings{Agent: "claude", MaxRounds: 3, Timeout: Duration(60 * time.Minute)}

// Parse reads and validates a config. Unknown keys are errors.
func Parse(data []byte) (*Config, error) {
	var config Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s is empty", Path)
		}
		return nil, fmt.Errorf("%s: %w", Path, err)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return &config, nil
}

var taskName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// Validate checks the values the YAML types cannot.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if c.Version != 1 {
		add("version: must be 1")
	}
	checkSettings := func(where string, s Settings) {
		if s.Agent != "" && !slices.Contains(Agents, s.Agent) {
			add("%s.agent: %q is not one of %s", where, s.Agent, strings.Join(Agents, ", "))
		}
		if s.MaxRounds < 0 {
			add("%s.max_rounds: must be at least 1", where)
		}
		if s.Timeout < 0 {
			add("%s.timeout: must not be negative", where)
		}
		for _, host := range s.Network {
			switch {
			case host == "open":
				add("%s.network: the network is open unless isolate_network is true, so open is not needed", where)
			case !hostPattern.MatchString(host):
				add("%s.network: %q is not a host name (or @preset)", where, host)
			}
		}
	}
	checkAccess := func(where string, a Access) {
		if a.Permission != "" && !slices.Contains(Permissions, a.Permission) {
			add("%s.permission: %q is not one of %s", where, a.Permission, strings.Join(Permissions, ", "))
		}
	}
	checkSettings("defaults", c.Defaults)
	checkAccess("access", c.Access)
	if c.Limits.RunsPerDay < 0 || c.Limits.RunsPerThread < 0 || c.Limits.Concurrent < 0 {
		add("limits: must not be negative")
	}
	if c.Trigger != "" && !strings.HasPrefix(c.Trigger, "@") && !strings.HasPrefix(c.Trigger, "/") {
		add("trigger: must start with @ or /")
	}
	for _, name := range c.TaskNames() {
		task := c.Tasks[name]
		where := "tasks." + name
		if task == nil {
			add("%s: is empty", where)
			continue
		}
		if !taskName.MatchString(name) || name == "doctor" {
			add("%s: names are lowercase letters, digits and dashes, and not doctor", where)
		}
		checkSettings(where, task.Settings)
		if _, err := ParseSchedule(task.Schedule); err != nil {
			add("%s.schedule: %v", where, err)
		}
		if task.Prompt == "" {
			add("%s.prompt: the path of the task's Markdown prompt is required", where)
		}
		if task.Output != "" && !slices.Contains(Outputs, task.Output) {
			add("%s.output: %q is not one of %s", where, task.Output, strings.Join(Outputs, ", "))
		}
	}
	if c.Issues != nil {
		checkSettings("issues", c.Issues.Settings)
		if c.Issues.Access != nil {
			checkAccess("issues.access", *c.Issues.Access)
		}
	}
	if c.Replies != nil {
		if c.Replies.Agent != "" || c.Replies.Model != "" {
			add("replies: agent and model come from the pull request (a reply uses the agent that opened it); set them on the task or issues")
		}
		checkSettings("replies", c.Replies.Settings)
		if c.Replies.Access != nil {
			checkAccess("replies.access", *c.Replies.Access)
		}
	}
	// network names hosts for an isolated sandbox only.
	resolved := map[string]Settings{"defaults": Resolve(c.Defaults)}
	for _, name := range c.TaskNames() {
		if c.Tasks[name] != nil {
			resolved["tasks."+name] = c.TaskSettings(name)
		}
	}
	if c.Issues != nil {
		resolved["issues"] = c.IssueSettings()
	}
	for _, where := range slices.Sorted(maps.Keys(resolved)) {
		if s := resolved[where]; len(s.Network) > 0 && !s.Isolated() {
			add("%s.network: lists hosts for an isolated sandbox, but isolate_network is not true there: set it, or remove network", where)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s:\n  %s", Path, strings.Join(problems, "\n  "))
	}
	return nil
}

var hostPattern = regexp.MustCompile(`^(@[a-z0-9-]+|(\*\.)?[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]+)?)$`)

// TaskNames are the tasks' names, sorted.
func (c *Config) TaskNames() []string {
	names := make([]string, 0, len(c.Tasks))
	for name := range c.Tasks {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// TriggerPhrase is the mention that starts runs.
func (c *Config) TriggerPhrase() string {
	if c.Trigger != "" {
		return c.Trigger
	}
	return DefaultTrigger
}

// IssuesEnabled reports whether issue runs are on.
func (c *Config) IssuesEnabled() bool { return c.Issues != nil && c.Issues.Enabled }

// IssueLabel is the label that starts an issue run.
func (c *Config) IssueLabel() string {
	if c.Issues != nil && c.Issues.Label != "" {
		return c.Issues.Label
	}
	return DefaultLabel
}

// RepliesEnabled reports whether PR replies are on (the default).
func (c *Config) RepliesEnabled() bool {
	return c.Replies == nil || c.Replies.Enabled == nil || *c.Replies.Enabled
}

// IssueAccess is who may start issue runs.
func (c *Config) IssueAccess() Access {
	if c.Issues != nil && c.Issues.Access != nil {
		return c.Issues.Access.withDefaults(c.Access)
	}
	return c.Access.withDefaults(Access{})
}

// ReplyAccess is who may start reply runs.
func (c *Config) ReplyAccess() Access {
	if c.Replies != nil && c.Replies.Access != nil {
		return c.Replies.Access.withDefaults(c.Access)
	}
	return c.Access.withDefaults(Access{})
}

func (a Access) withDefaults(parent Access) Access {
	if a.Permission == "" {
		a.Permission = parent.Permission
	}
	if a.Permission == "" {
		a.Permission = "write"
	}
	if a.Users == nil {
		a.Users = parent.Users
	}
	return a
}

// Resolve layers settings: the first non-empty value of each field wins, then
// the built-in defaults.
func Resolve(layers ...Settings) Settings {
	var out Settings
	for _, layer := range append(layers, builtin) {
		if out.Agent == "" {
			out.Agent = layer.Agent
		}
		if out.Model == "" {
			out.Model = layer.Model
		}
		if out.Effort == "" {
			out.Effort = layer.Effort
		}
		if out.MaxRounds == 0 {
			out.MaxRounds = layer.MaxRounds
		}
		if out.Timeout == 0 {
			out.Timeout = layer.Timeout
		}
		if out.Options == nil && len(layer.Options) > 0 {
			out.Options = layer.Options
		}
		if out.Setup == "" {
			out.Setup = layer.Setup
		}
		if out.IsolateNetwork == nil {
			out.IsolateNetwork = layer.IsolateNetwork
		}
		if out.Network == nil && layer.Network != nil {
			out.Network = layer.Network
		}
	}
	return out
}

// TaskSettings are a scheduled task's settings.
func (c *Config) TaskSettings(name string) Settings {
	return Resolve(c.Tasks[name].Settings, c.Defaults)
}

// IssueSettings are an issue run's settings.
func (c *Config) IssueSettings() Settings {
	var own Settings
	if c.Issues != nil {
		own = c.Issues.Settings
	}
	return Resolve(own, c.Defaults)
}

// ReplySettings are a reply run's settings: agent and model from the pull
// request being answered; the rest from replies, then the pull request's
// task or issue settings (fromPR), then defaults.
func (c *Config) ReplySettings(fromPR Settings) Settings {
	var own Settings
	if c.Replies != nil {
		own = c.Replies.Settings
	}
	pinned := Settings{Agent: fromPR.Agent, Model: fromPR.Model}
	return Resolve(pinned, own, fromPR, c.Defaults)
}

// TaskOutput is a task's output, pull-request by default.
func (t *Task) TaskOutput() string {
	if t.Output == "" {
		return "pull-request"
	}
	return t.Output
}
