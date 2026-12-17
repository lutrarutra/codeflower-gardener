// Package hostconfig is the gardener's own settings on the machine it runs
// on (serve.yml): which App it acts as, which repositories it serves, where
// GitHub's webhooks reach it, and how it runs the sandbox. The agents' API
// keys are in a separate file (secrets.env), never in serve.yml.
package hostconfig

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Config is serve.yml.
type Config struct {
	// Listen is where the webhook server listens (127.0.0.1:8787).
	Listen string `yaml:"listen,omitempty"`
	// PublicURL is the address GitHub reaches the server at (a tunnel or a
	// reverse proxy); serve points the App's webhook at PublicURL/webhook.
	PublicURL string `yaml:"public_url,omitempty"`
	App       App    `yaml:"app"`
	// Engine is docker or podman.
	Engine string `yaml:"engine,omitempty"`
	// Parallel is how many agent runs go on at once on this machine.
	Parallel int `yaml:"parallel,omitempty"`
	// Secrets is the file of the agents' API keys (KEY=value lines).
	Secrets string `yaml:"secrets,omitempty"`
	// State holds the chats' folders and the server's state.
	State string `yaml:"state,omitempty"`
	// ProjectsDir holds the code flower projects, one per repository
	// (gardener-OWNER-NAME); codeflower's own default when empty.
	ProjectsDir string `yaml:"projects_dir,omitempty"`
	// AgentsDir holds the agents codeflower installs for the runs (its
	// agents_dir); codeflower's own default (~/codeflower/agents), shared with
	// your own sandboxes, when empty.
	AgentsDir string `yaml:"agents_dir,omitempty"`
	// Codeflower is the codeflower command.
	Codeflower string `yaml:"codeflower,omitempty"`
	// CheckImage is the image tasks' check commands run in; the newest
	// code flower sandbox image on the machine when empty.
	CheckImage string `yaml:"check_image,omitempty"`
	// Repos are the repositories served, OWNER/NAME.
	Repos []string `yaml:"repos"`
	// Agents say what an agent's key in secrets.env is for, where it is not
	// the agent's one provider: OpenCode's, Copilot's or Pi's provider, or an
	// endpoint of your own (base_url) for dsh, OpenCode, Copilot or Pi. Here, and never in a repository's
	// config, where a change could send the key to another server.
	Agents map[string]Endpoint `yaml:"agents,omitempty"`

	// path is the file the config was read from; relative paths in it are
	// relative to its folder.
	path string
}

// Endpoint is what an agent's key is for, as code flower's config takes it
// (agents.<id>.provider, base_url and models).
type Endpoint struct {
	// Provider is one of OpenCode's providers (openrouter, anthropic, …) or
	// Copilot's (CopilotProviders) or Pi's (PiProviders), or a name of your own
	// with BaseURL.
	Provider string `yaml:"provider,omitempty"`
	// BaseURL is an OpenAI-compatible endpoint, such as https://llm.example.org/v1.
	BaseURL string `yaml:"base_url,omitempty"`
	// Models are the endpoint's models to offer; else those it lists.
	Models []string `yaml:"models,omitempty"`
}

// TakesEndpoint is whether an agent takes an endpoint of the user's own
// (base_url), and a provider (provider), as code flower's agent
// descriptors say.
func TakesEndpoint(agent string) (baseURL, provider bool) {
	several := agent == "opencode" || agent == "copilot" || agent == "pi"
	return agent == "dsh" || several, several
}

// CopilotProviders are the providers Copilot takes without base_url (those of
// the key proxy in Copilot's descriptor in codeflower-sandbox).
var CopilotProviders = []string{"openai", "anthropic", "openrouter"}

// PiProviders are the providers Pi takes without base_url (those of the key
// proxy in Pi's descriptor in codeflower-sandbox). A key of another of pi's
// providers goes into pi itself (/login in its terminal UI).
var PiProviders = []string{"openrouter", "anthropic", "openai", "deepseek", "google"}

// KnownProviders are the providers an agent takes without base_url, where it
// takes only some; nil where it takes any (OpenCode) or none.
func KnownProviders(agent string) []string {
	switch agent {
	case "copilot":
		return CopilotProviders
	case "pi":
		return PiProviders
	}
	return nil
}

// AgentName is how messages name an agent.
func AgentName(agent string) string {
	switch agent {
	case "copilot":
		return "Copilot"
	case "pi":
		return "Pi"
	}
	return agent
}

var providerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// CheckEndpoint checks one agent's entry under agents.
func CheckEndpoint(agent string, endpoint Endpoint) error {
	if problems := checkEndpoint(agent, endpoint); len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// checkEndpoint is CheckEndpoint's problems.
func checkEndpoint(agent string, endpoint Endpoint) []string {
	var problems []string
	baseURL, provider := TakesEndpoint(agent)
	where := "agents." + agent
	if !baseURL && !provider {
		return []string{fmt.Sprintf("%s: only dsh, opencode, copilot and pi take a provider or endpoint", where)}
	}
	if endpoint.Provider != "" && !provider {
		problems = append(problems, fmt.Sprintf("%s.provider: %s has one provider", where, agent))
	} else if endpoint.Provider != "" && !providerPattern.MatchString(endpoint.Provider) {
		problems = append(problems, fmt.Sprintf("%s.provider: %q is not a provider name", where, endpoint.Provider))
	} else if known := KnownProviders(agent); known != nil && endpoint.Provider != "" && endpoint.BaseURL == "" && !slices.Contains(known, endpoint.Provider) {
		problems = append(problems, fmt.Sprintf("%s.provider: %s knows %s; another provider needs its base_url", where, AgentName(agent), strings.Join(known, ", ")))
	}
	if endpoint.BaseURL != "" {
		u, err := url.Parse(endpoint.BaseURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			problems = append(problems, fmt.Sprintf("%s.base_url: %q is not an http(s) URL such as https://llm.example.org/v1", where, endpoint.BaseURL))
		}
	}
	if endpoint.Provider == "" && endpoint.BaseURL == "" {
		problems = append(problems, fmt.Sprintf("%s: give provider or base_url", where))
	}
	// Copilot offers a provider's models only as listed, and starts on the first.
	if len(endpoint.Models) > 0 && endpoint.BaseURL == "" && !(agent == "copilot" && endpoint.Provider != "") {
		problems = append(problems, fmt.Sprintf("%s.models: only with base_url", where))
	}
	for _, model := range endpoint.Models {
		if strings.TrimSpace(model) == "" || strings.ContainsAny(model, "\r\n") {
			problems = append(problems, fmt.Sprintf("%s.models: %q is not a model name", where, model))
		}
	}
	return problems
}

// App is the gardener's GitHub App.
type App struct {
	ID       int64  `yaml:"id"`
	ClientID string `yaml:"client_id,omitempty"`
	// Key is the private key file, WebhookSecret the file of the webhook's
	// secret.
	Key           string `yaml:"key"`
	WebhookSecret string `yaml:"webhook_secret"`
}

// Defaults.
const (
	DefaultListen   = "127.0.0.1:8787"
	DefaultEngine   = "docker"
	DefaultParallel = 2
	FileName        = "serve.yml"
	SecretsName     = "secrets.env"
)

// Directory is the gardener's config folder (~/.config/codeflower-gardener
// on Linux).
func Directory() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "codeflower-gardener"), nil
}

// DefaultPath is serve.yml in Directory.
func DefaultPath() (string, error) {
	directory, err := Directory()
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, FileName), nil
}

// DefaultState is where the chats live: $XDG_DATA_HOME/codeflower-gardener,
// else ~/.local/share/codeflower-gardener.
func DefaultState() string {
	if data := os.Getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "codeflower-gardener")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "codeflower-gardener")
}

// Load reads and checks serve.yml.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s does not exist: set the gardener up with `codeflower-gardener init`", path)
		}
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.path, _ = filepath.Abs(path)
	return c, nil
}

// Parse reads serve.yml's text, rejecting unknown keys.
// hostnamePattern is a DNS name: letters, digits and inner hyphens in each
// dot-separated label.
var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// CheckPublicURL reports whether address is an https:// address GitHub can
// send webhooks to: a host name or an IP address, with no path, so that a
// placeholder or a pasted typo fails here rather than on GitHub's page.
func CheckPublicURL(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%q must be an https:// address", address)
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil && !hostnamePattern.MatchString(host) {
		return fmt.Errorf("%q: %q is not a host name", address, host)
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("%q must be only the address (https://HOST), without a path: the webhook is at /webhook under it", address)
	}
	return nil
}

func Parse(data []byte) (*Config, error) {
	c := &Config{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(c); err != nil {
		return nil, err
	}
	return c, c.Validate()
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// Validate checks the settings.
func (c *Config) Validate() error {
	var problems []string
	if c.App.ID <= 0 {
		problems = append(problems, "app.id is missing")
	}
	if c.App.Key == "" {
		problems = append(problems, "app.key (the App's private key file) is missing")
	}
	if c.App.WebhookSecret == "" {
		problems = append(problems, "app.webhook_secret (the file of the webhook's secret) is missing")
	}
	if c.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Listen); err != nil {
			problems = append(problems, fmt.Sprintf("listen %q is not HOST:PORT", c.Listen))
		}
	}
	if c.PublicURL != "" {
		if err := CheckPublicURL(c.PublicURL); err != nil {
			problems = append(problems, "public_url: "+err.Error())
		}
	}
	if c.Engine != "" && c.Engine != "docker" && c.Engine != "podman" {
		problems = append(problems, fmt.Sprintf("engine %q: choose docker or podman", c.Engine))
	}
	if c.Parallel < 0 {
		problems = append(problems, "parallel must be 1 or more")
	}
	seen := map[string]bool{}
	for _, repo := range c.Repos {
		switch {
		case !repoPattern.MatchString(repo):
			problems = append(problems, fmt.Sprintf("repos: %q is not OWNER/NAME", repo))
		case seen[strings.ToLower(repo)]:
			problems = append(problems, fmt.Sprintf("repos: %s is listed twice", repo))
		}
		seen[strings.ToLower(repo)] = true
	}
	for _, agent := range slices.Sorted(maps.Keys(c.Agents)) {
		problems = append(problems, checkEndpoint(agent, c.Agents[agent])...)
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// Path is the file the config was read from.
func (c *Config) Path() string { return c.path }

// SetPath sets the file the config is saved to and its paths are relative
// to.
func (c *Config) SetPath(path string) { c.path, _ = filepath.Abs(path) }

// resolve makes a path from the config absolute: ~ is the home folder, and a
// relative path is relative to the config's folder.
func (c *Config) resolve(path string) string {
	if path == "" {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	if !filepath.IsAbs(path) && c.path != "" {
		path = filepath.Join(filepath.Dir(c.path), path)
	}
	return path
}

// ListenAddress is Listen or its default.
func (c *Config) ListenAddress() string { return first(c.Listen, DefaultListen) }

// EngineName is Engine or its default.
func (c *Config) EngineName() string { return first(c.Engine, DefaultEngine) }

// Workers is Parallel or its default.
func (c *Config) Workers() int {
	if c.Parallel > 0 {
		return c.Parallel
	}
	return DefaultParallel
}

// StateDirectory is State, resolved, or its default.
func (c *Config) StateDirectory() string {
	if c.State == "" {
		return DefaultState()
	}
	return c.resolve(c.State)
}

// ProjectsDirectory is ProjectsDir resolved, or ~/codeflower/projects
// (codeflower's default).
func (c *Config) ProjectsDirectory() string {
	if c.ProjectsDir == "" {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, "codeflower", "projects")
	}
	return c.resolve(c.ProjectsDir)
}

// AgentsDirectory is AgentsDir resolved, or empty for codeflower's default.
func (c *Config) AgentsDirectory() string { return c.resolve(c.AgentsDir) }

// CodeflowerCommand is Codeflower or "codeflower".
func (c *Config) CodeflowerCommand() string {
	return first(c.resolveCommand(c.Codeflower), "codeflower")
}

func (c *Config) resolveCommand(command string) string {
	if strings.ContainsRune(command, '/') {
		return c.resolve(command)
	}
	return command
}

// KeyFile, SecretFile and SecretsFile are the resolved paths of the App's
// key, the webhook's secret and the agents' keys.
func (c *Config) KeyFile() string    { return c.resolve(c.App.Key) }
func (c *Config) SecretFile() string { return c.resolve(c.App.WebhookSecret) }
func (c *Config) SecretsFile() string {
	return c.resolve(first(c.Secrets, SecretsName))
}

// Serves reports whether a repository is one of Repos (case aside, as
// GitHub's names).
func (c *Config) Serves(repo string) bool {
	return slices.ContainsFunc(c.Repos, func(r string) bool { return strings.EqualFold(r, repo) })
}

// Canonical is the repository as Repos spells it, or repo itself.
func (c *Config) Canonical(repo string) string {
	for _, r := range c.Repos {
		if strings.EqualFold(r, repo) {
			return r
		}
	}
	return repo
}

// AddRepo adds a repository unless it is there.
func (c *Config) AddRepo(repo string) bool {
	if c.Serves(repo) {
		return false
	}
	c.Repos = append(c.Repos, repo)
	return true
}

// ProjectName is the code flower project of a repository.
func ProjectName(repo string) string {
	return "gardener-" + strings.ToLower(strings.ReplaceAll(repo, "/", "-"))
}

// ProjectDirectory is the code flower project folder of a repository.
func (c *Config) ProjectDirectory(repo string) string {
	return filepath.Join(c.ProjectsDirectory(), ProjectName(repo))
}

const header = `# codeflower-gardener's settings on this machine (see its README).
# Run it with: codeflower-gardener serve
`

// Save writes the config to its path (0600: it names the key files).
func (c *Config) Save() error {
	if c.path == "" {
		return errors.New("the config has no path")
	}
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	return writeAtomically(c.path, append([]byte(header), data...), 0o600)
}

// ReadSecret reads a one-line secret file (the webhook's secret).
func ReadSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return secret, nil
}

var secretLine = regexp.MustCompile(`^(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

// ReadSecrets reads a KEY=value file: blank lines and # comments are
// skipped, and a value may be quoted. A missing file is no secrets.
func ReadSecrets(path string) (map[string]string, error) {
	secrets := map[string]string{}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return secrets, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by other users: chmod 600 it", path)
	}
	scanner := bufio.NewScanner(file)
	number := 0
	for scanner.Scan() {
		number++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		match := secretLine.FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("%s:%d is not KEY=value", path, number)
		}
		value := strings.TrimSpace(match[2])
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		secrets[match[1]] = value
	}
	return secrets, scanner.Err()
}

// SetSecret writes or replaces one KEY=value line, keeping the file 0600.
func SetSecret(path, key, value string) error {
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			if match := secretLine.FindStringSubmatch(strings.TrimSpace(line)); match != nil && match[1] == key {
				continue
			}
			lines = append(lines, line)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		lines = append(lines, "# The agents' API keys for codeflower-gardener. Keep this file private (0600).")
	}
	lines = append(lines, key+"="+value)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomically(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// WriteFile writes a private file (a key or a secret), 0600.
func WriteFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomically(path, data, 0o600)
}

func writeAtomically(path string, data []byte, mode os.FileMode) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
