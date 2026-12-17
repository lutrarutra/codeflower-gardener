package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lutrarutra/codeflower-gardener/internal/agentrun"
	"github.com/lutrarutra/codeflower-gardener/internal/appauth"
	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/plan"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/serve"
	"github.com/lutrarutra/codeflower-gardener/internal/setup"
	"github.com/lutrarutra/codeflower-gardener/internal/worker"
)

// host is the gardener's setup on this machine, read from serve.yml.
type host struct {
	config  *hostconfig.Config
	app     *appauth.App
	secrets map[string]string
}

func loadHost(path func() (string, error)) (*host, error) {
	file, err := path()
	if err != nil {
		return nil, err
	}
	config, err := hostconfig.Load(file)
	if err != nil {
		return nil, err
	}
	key, err := os.ReadFile(config.KeyFile())
	if err != nil {
		return nil, fmt.Errorf("the App's key: %w", err)
	}
	secrets, err := hostconfig.ReadSecrets(config.SecretsFile())
	if err != nil {
		return nil, err
	}
	return &host{config: config, app: &appauth.App{ID: config.App.ID, Key: key}, secrets: secrets}, nil
}

// secret reads an agent's key: secrets.env first, then the environment.
func (h *host) secret(name string) string {
	if value := h.secrets[name]; value != "" {
		return value
	}
	return os.Getenv(name)
}

func (h *host) checker() *preflight.Checker {
	return &preflight.Checker{Getenv: h.secret, AgentEndpoints: h.config.Agents}
}

// runner runs the agents with codeflower, as serve.yml says.
func (h *host) runner() *agentrun.Runner {
	return &agentrun.Runner{Codeflower: h.config.CodeflowerCommand(), Engine: h.config.EngineName(), Secrets: h.secret, CheckImage: h.config.CheckImage, Endpoints: h.config.Agents, AgentsDir: h.config.AgentsDirectory()}
}

// servedAgents are the agents the served repositories' configs run, read
// from their default branches; a repository whose config cannot be read is
// left out (doctor names it).
func (h *host) servedAgents(ctx context.Context) []string {
	var agents []string
	for _, repo := range h.config.Repos {
		api := h.repoAPI(repo)
		repository, err := api.Repository(ctx)
		if err != nil {
			continue
		}
		data, err := api.File(ctx, config.Path, repository.DefaultBranch)
		if err != nil {
			continue
		}
		cfg, err := config.Parse(data)
		if err != nil {
			continue
		}
		for _, agent := range repositoryAgents(cfg) {
			if !slices.Contains(agents, agent) {
				agents = append(agents, agent)
			}
		}
	}
	return agents
}

// repoAPI is a repository's client, as planning and the worker use it.
func (h *host) repoAPI(repo string) *github.Client { return h.app.Repo(repo) }

func serveCommand(path func() (string, error)) *cobra.Command {
	var publicURL string
	command := &cobra.Command{
		Use:   "serve",
		Short: "Run the gardener: take the App's webhooks and run the repositories' tasks",
		Long: `Run the gardener until it is stopped (Ctrl-C, or SIGTERM from systemd).

It listens for the App's webhooks on serve.yml's listen address (127.0.0.1:8787
by default); make that reachable at public_url with a tunnel or a reverse proxy.
On start it points the App's webhook at public_url/webhook, asks GitHub to send
again the deliveries it missed while it was down, continues runs a stop
interrupted, and runs scheduled tasks whose time came meanwhile (up to a week
back).`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			h, err := loadHost(path)
			if err != nil {
				return err
			}
			if publicURL != "" {
				h.config.PublicURL = publicURL
				if err := h.config.Validate(); err != nil {
					return err
				}
			}
			if len(h.config.Repos) == 0 {
				return fmt.Errorf("%s lists no repos: add one with `codeflower-gardener init` in its checkout", h.config.Path())
			}
			if _, err := exec.LookPath(h.config.CodeflowerCommand()); err != nil {
				return fmt.Errorf("the gardener runs agents with codeflower, which is not installed here (see https://docs.codeflower.app): %w", err)
			}
			secret, err := hostconfig.ReadSecret(h.config.SecretFile())
			if err != nil {
				return fmt.Errorf("the webhook's secret: %w", err)
			}
			identity, err := h.app.Describe(ctx)
			if err != nil {
				return err
			}
			bot := identity.Bot()
			var botID int64
			if user, err := h.repoAPI(h.config.Repos[0]).User(ctx, bot); err == nil {
				botID = user.ID
			}
			store := &chats.Store{Root: h.config.StateDirectory()}
			runner := h.runner()
			out := command.ErrOrStderr()
			// The served repositories' agents, installed meanwhile: runs
			// that start before this ends wait for the same download.
			go func() {
				if err := runner.InstallAgents(ctx, h.servedAgents(ctx), out); err != nil && ctx.Err() == nil {
					fmt.Fprintf(out, "installing the agents: %v\n", err)
				}
			}()
			w := &worker.Worker{
				Store: store, Runner: runner,
				GitHub:      func(repo string) worker.API { return h.repoAPI(repo) },
				Remote:      func(repo string) string { return "https://github.com/" + repo + ".git" },
				Token:       h.app.Token,
				Project:     h.config.ProjectDirectory,
				ProjectName: hostconfig.ProjectName,
				Bot:         bot, BotID: botID, Log: out,
			}
			server := &serve.Server{
				Config: h.config, App: h.app, Bot: bot, Secret: []byte(secret), Store: store, Worker: w,
				API:     func(repo string) plan.API { return h.repoAPI(repo) },
				Checker: h.checker(), Log: out,
			}
			fmt.Fprintf(out, "codeflower-gardener as %s; chats in %s, projects in %s\n", bot, h.config.StateDirectory(), h.config.ProjectsDirectory())
			return server.Run(ctx)
		},
	}
	command.Flags().StringVar(&publicURL, "public-url", "", "the address GitHub reaches this machine at, instead of serve.yml's public_url (e.g. a quick tunnel's)")
	return command
}

func runCommand(path func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "run OWNER/NAME TASK",
		Short: "Run a repository's task now (or doctor), through the running gardener",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			file, err := path()
			if err != nil {
				return err
			}
			config, err := hostconfig.Load(file)
			if err != nil {
				return err
			}
			answer, err := serve.Dial(config).Dispatch(command.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			for _, note := range answer.Notes {
				fmt.Fprintln(out, note)
			}
			for _, failure := range answer.Failures {
				fmt.Fprintln(out, "✗", failure)
			}
			for _, chat := range answer.Runs {
				fmt.Fprintf(out, "Queued chat %s.\n", chat)
			}
			if answer.Error != "" {
				return errors.New(answer.Error)
			}
			if len(answer.Failures) > 0 {
				return fmt.Errorf("%d problem(s)", len(answer.Failures))
			}
			return nil
		},
	}
}

func statusCommand(path func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the running gardener's queue",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			file, err := path()
			if err != nil {
				return err
			}
			config, err := hostconfig.Load(file)
			if err != nil {
				return err
			}
			snapshot, err := serve.Dial(config).Status(command.Context())
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			list := func(title string, chats []string) {
				if len(chats) == 0 {
					fmt.Fprintf(out, "%s: none\n", title)
					return
				}
				fmt.Fprintf(out, "%s:\n  %s\n", title, strings.Join(chats, "\n  "))
			}
			list("Running", snapshot.Running)
			list("Waiting", snapshot.Waiting)
			list("Next, after the run going on", snapshot.Next)
			return nil
		},
	}
}

func loginCommand(path func() (string, error)) *cobra.Command {
	var agent string
	command := &cobra.Command{
		Use:   "login OWNER/NAME",
		Short: "Sign an agent in for a repository's runs (in its code flower project)",
		Long: `Open the agent's own terminal UI here, in a sandbox on the repository's
project: sign in there (a subscription works, not only an API key), then quit
it, and the sandbox ends. The gardener's runs of that repository use this
sign-in whenever secrets.env has no API key for the agent.`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			file, err := path()
			if err != nil {
				return err
			}
			config, err := hostconfig.Load(file)
			if err != nil {
				return err
			}
			repo := args[0]
			if !config.Serves(repo) {
				return fmt.Errorf("%s is not in %s's repos", repo, config.Path())
			}
			if agent == "" {
				p := newPrompter(command.InOrStdin(), command.OutOrStdout())
				n, err := p.choose("Which agent?", agentOptions(), 0)
				if err != nil {
					return err
				}
				agent = knownAgents()[n]
			}
			return signInAgent(command.Context(), config, repo, agent, command.ErrOrStderr())
		},
	}
	command.Flags().StringVar(&agent, "agent", "", "the agent to sign in: "+strings.Join(knownAgents(), ", ")+" (asked if left out)")
	return command
}

// signInAgent opens agent's own terminal UI in this terminal, in a sandbox on
// repo's project (codeflower tui), for the user to sign in; the sign-in stays
// in the project and the sandbox ends with the terminal UI. Used by login and
// by init.
func signInAgent(ctx context.Context, config *hostconfig.Config, repo, agent string, out io.Writer) error {
	if !contains(knownAgents(), agent) {
		return fmt.Errorf("agent %q: choose one of %s", agent, strings.Join(knownAgents(), ", "))
	}
	if terms := preflight.SignInTerms[agent]; terms != "" && preflight.Credentials[agent][0].Kind == "api_key" {
		fmt.Fprintf(out, "Note: %s. %s in secrets.env takes its place.\n", terms, preflight.Credentials[agent][0].Variable)
	} else if terms != "" {
		fmt.Fprintf(out, "Note: %s.\n", terms)
	}
	project := config.ProjectDirectory(config.Canonical(repo))
	if err := os.MkdirAll(project, 0o700); err != nil {
		return err
	}
	fmt.Fprintf(out, "Opening %s's terminal UI in a sandbox on project %s.\n", agent, project)
	hint := signInHints[agent]
	if hint == "" {
		hint = "it asks on its first start"
	}
	fmt.Fprintf(out, "Sign in there (%s), then quit it (/exit, or Ctrl+C there).\n\n", hint)
	tui := exec.CommandContext(ctx, config.CodeflowerCommand(), "tui", "--engine", config.EngineName(), "--state", project, "--agent", agent)
	tui.Stdin, tui.Stdout, tui.Stderr = os.Stdin, os.Stdout, os.Stderr
	tui.Cancel = func() error { return tui.Process.Signal(os.Interrupt) }
	tui.WaitDelay = 30 * time.Second
	err := tui.Run()
	if ctx.Err() != nil {
		return nil // stopped with Ctrl-C
	}
	if err != nil {
		return fmt.Errorf("%s's terminal UI: %w", agent, err)
	}
	return nil
}

// signInHints say how each agent's terminal UI signs in.
var signInHints = map[string]string{
	"claude":   "type /login and choose your subscription or a key",
	"opencode": "type /connect and choose a provider",
	// Its terms page comes first, with the box that lets Google use your data ticked.
	"antigravity": "it asks on its first start: its terms page, where you can untick data use, then Google's sign-in, whose code you paste back",
	"copilot":     "type /login, open the link it shows and enter its code, with the GitHub account whose Copilot plan the gardener uses",
	"pi":          "type /login and add a provider's API key (or sign in with an account, whose terms may not allow a gardener)",
}

func doctorCommand(path func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the gardener's setup on this machine and in each repository",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return doctor(command.Context(), path, command.OutOrStdout())
		},
	}
}

func doctor(ctx context.Context, path func() (string, error), out io.Writer) error {
	problems := 0
	ok := func(format string, args ...any) { fmt.Fprintf(out, "✓ "+format+"\n", args...) }
	bad := func(format string, args ...any) {
		problems++
		fmt.Fprintf(out, "✗ "+format+"\n", args...)
	}
	warn := func(format string, args ...any) { fmt.Fprintf(out, "! "+format+"\n", args...) }

	h, err := loadHost(path)
	if err != nil {
		bad("%v", err)
		return fmt.Errorf("%d problem(s)", problems)
	}
	ok("%s", h.config.Path())
	identity, err := h.app.Describe(ctx)
	if err != nil {
		bad("the App: %v", err)
		return fmt.Errorf("%d problem(s)", problems)
	}
	ok("App %s (id %d): %s", identity.Slug, identity.ID, identity.HTMLURL)
	if _, err := hostconfig.ReadSecret(h.config.SecretFile()); err != nil {
		bad("the webhook's secret: %v", err)
	}
	// A running serve may have been given another address (--public-url,
	// e.g. a quick tunnel's): the webhook should point at that one.
	snapshot, serveErr := serve.Dial(h.config).Status(ctx)
	publicURL, source := h.config.PublicURL, "serve.yml's public_url"
	if serveErr == nil && snapshot.PublicURL != "" {
		publicURL, source = snapshot.PublicURL, "the address serve runs with"
	}
	if hook, err := h.app.Hook(ctx); err != nil {
		bad("the App's webhook: %v", err)
	} else {
		want := strings.TrimSuffix(publicURL, "/") + "/webhook"
		switch {
		case publicURL == "":
			warn("serve.yml has no public_url: pass serve --public-url, or GitHub cannot reach the gardener")
		case hook.URL != want && serveErr == nil:
			bad("the App's webhook points at %s, not %s (%s): restart serve", hook.URL, want, source)
		case hook.URL != want:
			warn("the App's webhook points at %s, not %s: serve fixes this when it starts", hook.URL, want)
		default:
			ok("the App's webhook points at %s", hook.URL)
		}
		if hook.Secret == "" {
			bad("the App's webhook has no secret: set the one in %s on the App's settings page", h.config.SecretFile())
		}
	}
	if deliveries, err := h.app.Deliveries(ctx, time.Now().Add(-72*time.Hour)); err == nil && len(deliveries) > 0 {
		latest := deliveries[0]
		if latest.OK() {
			ok("the latest webhook delivery (%s, %s) reached the gardener", latest.Event, latest.DeliveredAt.Local().Format("Jan 2 15:04"))
		} else {
			warn("the latest webhook delivery (%s, %s) failed: %d %s. Is serve running, and the tunnel up?", latest.Event, latest.DeliveredAt.Local().Format("Jan 2 15:04"), latest.StatusCode, latest.Status)
		}
	}
	if codeflower, err := exec.LookPath(h.config.CodeflowerCommand()); err != nil {
		bad("codeflower is not installed (see https://docs.codeflower.app)")
	} else if version, err := exec.CommandContext(ctx, codeflower, "--version").Output(); err == nil {
		ok("%s", strings.TrimSpace(string(version)))
	}
	if _, err := exec.LookPath(h.config.EngineName()); err != nil {
		bad("%s is not installed", h.config.EngineName())
	} else {
		ok("engine %s", h.config.EngineName())
	}
	if serveErr == nil {
		ok("serve is running: %d run(s) going on, %d waiting", len(snapshot.Running), len(snapshot.Waiting))
	} else {
		warn("serve is not running")
	}
	if len(h.config.Repos) == 0 {
		bad("serve.yml lists no repos")
	}
	for _, repo := range h.config.Repos {
		fmt.Fprintf(out, "\n%s (project %s)\n", repo, hostconfig.ProjectName(repo))
		installed, granted, err := h.app.Installation(ctx, repo)
		switch {
		case err != nil:
			bad("the App's installation: %v", err)
			continue
		case !installed:
			bad("the App is not installed: %s/installations/new", identity.HTMLURL)
			continue
		}
		if missing := setup.MissingPermissions(granted); len(missing) > 0 {
			bad("the installation lacks %s: accept the App's permissions in the repository's settings", strings.Join(missing, ", "))
			continue
		}
		ok("the App is installed with the permissions it needs")
		planner := &plan.Planner{API: h.repoAPI(repo), Repo: repo, Bot: identity.Bot(), Checker: h.checker(), Now: time.Now}
		result, err := planner.Plan(ctx, event.Dispatched(repo, event.DoctorTask))
		if err != nil {
			bad("%v", err)
			continue
		}
		for _, note := range result.Notes {
			ok("%s", note)
		}
		for _, failure := range result.Failures {
			bad("%s", failure)
		}
		if warning := triggerWarning(ctx, h.repoAPI(repo), identity.Bot()); warning != "" {
			warn("%s", warning)
		}
		for _, warning := range credentialWarnings(ctx, h.repoAPI(repo), h.checker(), h.config.ProjectDirectory(repo)) {
			warn("%s", warning)
		}
	}
	if agents := h.servedAgents(ctx); len(agents) > 0 && problems == 0 {
		fmt.Fprintf(out, "\nInstalling %s (codeflower agents install)\n", strings.Join(agents, ", "))
		if err := h.runner().InstallAgents(ctx, agents, out); err != nil {
			bad("%v", err)
		} else {
			ok("%s installed", strings.Join(agents, ", "))
		}
	}
	if problems > 0 {
		return fmt.Errorf("%d problem(s)", problems)
	}
	fmt.Fprintln(out, "\nAll good.")
	return nil
}

// credentialWarnings warn about credentials of the repository's agents that
// the agent in the sandbox can read, which a prompt injection in an issue or
// comment could make it send out: on a public repository, a subscription
// token or a sign-in; anywhere, a sign-in in the project that silently takes
// the place of an API key code flower would keep outside the sandbox, and a
// sign-in the agent's terms likely forbid in a gardener (SignInTerms).
func credentialWarnings(ctx context.Context, api *github.Client, checker *preflight.Checker, project string) []string {
	repository, err := api.Repository(ctx)
	if err != nil {
		return nil
	}
	data, err := api.File(ctx, config.Path, repository.DefaultBranch)
	if err != nil {
		return nil
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return nil
	}
	var warnings []string
	for _, agent := range repositoryAgents(cfg) {
		signIn := projectSignIn(project, agent)
		credential, _, keyed := checker.Choose(agent)
		switch {
		// Copilot uses both: the sign-in for GitHub's models, the key for the provider's.
		case keyed && signIn != "" && !checker.Readable(agent, credential) && agent != "copilot":
			warnings = append(warnings, fmt.Sprintf("%s: the sign-in in %s takes the place of %s, and the agent can read it; remove that file to use the key, which code flower keeps outside the sandbox", agent, signIn, credential.Variable))
		case !repository.Private && keyed && checker.Readable(agent, credential):
			warnings = append(warnings, fmt.Sprintf("%s: %s is in the sandbox, where the agent can read it, and anyone can write issues here: a prompt injection could make the agent send it out. An API key with a spending limit is safer", agent, credential.Variable))
		case !repository.Private && !keyed:
			warnings = append(warnings, fmt.Sprintf("%s: the sign-in is stored in the project with a refresh token, where the agent can read it, and anyone can write issues here: a prompt injection could make the agent send it out. An API key with a spending limit is safer", agent))
		}
		if preflight.TermsApply(agent, credential, keyed, signIn != "") {
			warnings = append(warnings, fmt.Sprintf("%s: %s", agent, preflight.SignInTerms[agent]))
		}
	}
	return warnings
}

// repositoryAgents are the agents a repository's config runs.
func repositoryAgents(cfg *config.Config) []string {
	seen := map[string]bool{}
	var agents []string
	add := func(s config.Settings) {
		if s.Agent != "" && !seen[s.Agent] {
			seen[s.Agent] = true
			agents = append(agents, s.Agent)
		}
	}
	for _, name := range cfg.TaskNames() {
		add(cfg.TaskSettings(name))
	}
	if cfg.IssuesEnabled() || cfg.RepliesEnabled() {
		add(cfg.IssueSettings())
	}
	return agents
}

// projectSignIn is the file of the agent's own sign-in in the project, when
// it has one: the agent keeps it over a key the config gives it.
func projectSignIn(project, agent string) string {
	switch agent {
	case "claude":
		path := filepath.Join(project, "harness", "claude", ".credentials.json")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	case "antigravity":
		path := filepath.Join(project, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	case "copilot":
		// `copilot login` saves the accounts it signed in with here.
		path := filepath.Join(project, "harness", "copilot", "config.json")
		data, err := os.ReadFile(path)
		var config struct {
			LoggedInUsers []json.RawMessage `json:"loggedInUsers"`
			LastLoggedIn  json.RawMessage   `json:"lastLoggedInUser"`
		}
		// It starts with `//` comment lines, so it is not plain JSON.
		data = copilotComment.ReplaceAll(data, nil)
		if err == nil && json.Unmarshal(data, &config) == nil &&
			(len(config.LoggedInUsers) > 0 || len(config.LastLoggedIn) > 0 && string(config.LastLoggedIn) != "null") {
			return path
		}
	case "pi":
		// pi's /login saves its keys and accounts here, by provider.
		path := filepath.Join(project, "harness", "pi", "auth.json")
		data, err := os.ReadFile(path)
		var auth map[string]json.RawMessage
		if err == nil && json.Unmarshal(data, &auth) == nil && len(auth) > 0 {
			return path
		}
	case "codex":
		path := filepath.Join(project, "harness", "codex", "auth.json")
		data, err := os.ReadFile(path)
		var auth struct {
			Tokens json.RawMessage `json:"tokens"`
		}
		if err == nil && json.Unmarshal(data, &auth) == nil && len(auth.Tokens) > 0 && string(auth.Tokens) != "null" {
			return path
		}
	}
	return ""
}

// copilotComment matches a whole-line `//` comment in Copilot's config.json.
var copilotComment = regexp.MustCompile(`(?m)^[ \t]*//.*$`)

// triggerWarning warns when a repository's own trigger is someone's GitHub
// account: every mention would notify them. The default trigger's name is
// reserved by an organization of code flower's.
func triggerWarning(ctx context.Context, api *github.Client, bot string) string {
	repository, err := api.Repository(ctx)
	if err != nil {
		return ""
	}
	data, err := api.File(ctx, config.Path, repository.DefaultBranch)
	if err != nil {
		return ""
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return ""
	}
	trigger := cfg.TriggerPhrase()
	name, mention := strings.CutPrefix(trigger, "@")
	if !mention || trigger == config.DefaultTrigger || strings.EqualFold(name+"[bot]", bot) {
		return ""
	}
	user, err := api.User(ctx, name)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("the trigger %s is the GitHub account of @%s (%s): every mention notifies it. Use a name nobody has, or one you own", trigger, user.Login, strings.ToLower(user.Type))
}
