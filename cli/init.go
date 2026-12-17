package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/lutrarutra/codeflower-gardener/internal/appauth"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/setup"
)

type initOptions struct {
	repo, org, agent, appName, publicURL string
	filesOnly, noPR                      bool
	apiBase, webBase                     string
}

func initCommand(path func() (string, error)) *cobra.Command {
	var o initOptions
	command := &cobra.Command{
		Use:   "init",
		Short: "Set the gardener up for the repository of this folder",
		Long: `Set the gardener up, on this machine, for the repository of the current folder:

  1. ask for the address GitHub's webhooks will reach this machine at;
  2. create the gardener's GitHub App (two clicks in the browser), with its
     webhook at that address, or reuse the one serve.yml names; and check
     that it is installed on the repository;
  3. ask for the agent and how it signs in: an API key (checked, then kept in
     secrets.env next to serve.yml) or a sign-in in the repository's code
     flower project, which it offers to do at the end in the agent's own
     terminal UI (or later with codeflower-gardener login);
  4. add the repository to serve.yml;
  5. write .github/codeflower-gardener.yml on a branch and open a pull request
     with it.

Nothing is stored in the repository's settings: the App's key and the agents'
keys stay on this machine. --files-only writes the repository's file and does
nothing else.`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return runInit(command.Context(), o, path, command.InOrStdin(), command.OutOrStdout())
		},
	}
	command.Flags().StringVar(&o.repo, "repo", "", "the repository, OWNER/NAME (default: from git)")
	command.Flags().StringVar(&o.publicURL, "public-url", "", "the https address GitHub's webhooks reach this machine at")
	command.Flags().StringVar(&o.org, "org", "", "create the App for this organization instead of your account")
	command.Flags().StringVar(&o.appName, "app-name", "", "the new App's name (default OWNER-gardener)")
	command.Flags().StringVar(&o.agent, "agent", "", "the agent: "+strings.Join(config.Agents, ", "))
	command.Flags().BoolVar(&o.filesOnly, "files-only", false, "only write the repository's config")
	command.Flags().BoolVar(&o.noPR, "no-pr", false, "write the config but do not commit it or open a pull request")
	command.Flags().StringVar(&o.apiBase, "api-url", github.DefaultAPI, "GitHub's API")
	command.Flags().StringVar(&o.webBase, "web-url", "https://github.com", "GitHub's site")
	_ = command.Flags().MarkHidden("api-url")
	_ = command.Flags().MarkHidden("web-url")
	return command
}

// agentDetails describe the agents in init's menu.
var agentDetails = map[string]string{
	"claude":      "Claude Code (Anthropic)",
	"codex":       "Codex (OpenAI)",
	"dsh":         "DeepSeek's dsh, or an OpenAI-compatible endpoint of your own",
	"opencode":    "OpenCode: OpenRouter, Anthropic, OpenAI, an endpoint of your own, …",
	"antigravity": "Antigravity (Google's Gemini), with a Gemini API key",
	"copilot":     "GitHub Copilot: a machine account's GitHub token, or OpenAI, Anthropic, OpenRouter or an endpoint of your own",
	"pi":          "Pi, extended with pi packages: OpenRouter, Anthropic, OpenAI, DeepSeek, Google or an endpoint of your own",
}

// knownAgents are config.Agents, for code where config names serve.yml.
func knownAgents() []string { return config.Agents }

// agentOptions are the agents, for a menu.
func agentOptions() []option {
	var options []option
	for _, agent := range config.Agents {
		options = append(options, option{Key: agent, Label: agent, Detail: agentDetails[agent]})
	}
	return options
}

func runInit(ctx context.Context, o initOptions, path func() (string, error), stdin io.Reader, out io.Writer) error {
	p := newPrompter(stdin, out)
	ask := p.ask
	top, err := gitOutput(".", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("run init inside the repository's git checkout: %w", err)
	}
	if o.repo == "" {
		o.repo = repoFromGit(top)
	}
	if o.repo == "" {
		return fmt.Errorf("could not tell the repository from git's origin: pass --repo OWNER/NAME")
	}
	owner, _, _ := strings.Cut(o.repo, "/")
	fmt.Fprintf(out, "Setting up codeflower-gardener for %s.\n\n", o.repo)

	if o.agent == "" {
		n, err := p.choose("Which agent?", agentOptions(), 0)
		if err != nil {
			return err
		}
		o.agent = config.Agents[n]
	}
	if !contains(config.Agents, o.agent) {
		return fmt.Errorf("agent %q: choose one of %s", o.agent, strings.Join(config.Agents, ", "))
	}
	data := setup.FileData{Agent: o.agent, Trigger: config.DefaultTrigger, Label: config.DefaultLabel}
	var signIn bool
	var host *hostconfig.Config

	if !o.filesOnly {
		if _, err := exec.LookPath("gh"); err != nil {
			return fmt.Errorf("init needs the GitHub CLI (gh), signed in with write access to %s; or use --files-only", o.repo)
		}
		file, err := path()
		if err != nil {
			return err
		}
		host, err = loadOrNewHost(file)
		if err != nil {
			return err
		}

		// 1. Where GitHub reaches this machine.
		if o.publicURL == "" {
			o.publicURL = host.PublicURL
		}
		if o.publicURL == "" {
			fmt.Fprintln(out, "GitHub sends the App's webhooks to an https address that reaches this machine:")
			fmt.Fprintln(out, "a tunnel (Tailscale Funnel, a Cloudflare tunnel, ngrok) or a reverse proxy to")
			fmt.Fprintf(out, "%s. No inbound port is needed with a tunnel. See the README.\n", host.ListenAddress())
			o.publicURL = ask("Public address (https://…)", "")
		}
		if err := hostconfig.CheckPublicURL(o.publicURL); err != nil {
			return err
		}
		host.PublicURL = strings.TrimSuffix(o.publicURL, "/")
		hookURL := host.PublicURL + "/webhook"

		// 2. The App.
		app, slug, appURL, err := chooseApp(ctx, o, host, owner, hookURL, out)
		if err != nil {
			return err
		}
		for {
			installed, granted, err := app.Installation(ctx, o.repo)
			if err != nil {
				return fmt.Errorf("checking the App's installation: %w", err)
			}
			if installed {
				if missing := setup.MissingPermissions(granted); len(missing) > 0 {
					return fmt.Errorf("the App's installation lacks %s: accept its new permissions in the repository's Settings → GitHub Apps", strings.Join(missing, ", "))
				}
				fmt.Fprintf(out, "The App %s is installed on %s.\n\n", slug, o.repo)
				break
			}
			install := appURL + "/installations/new"
			fmt.Fprintf(out, "Install the App on %s: %s\n", o.repo, install)
			openBrowser(install)
			if answer := ask("Press Enter when it is installed (q to stop)", ""); answer == "q" {
				return fmt.Errorf("stopped before the App was installed")
			}
		}

		// 3. The agent's sign-in.
		signIn, err = askCredential(ctx, o.agent, host, p)
		if err != nil {
			return err
		}

		// 4. serve.yml.
		host.AddRepo(o.repo)
		if err := host.Save(); err != nil {
			return err
		}
		fmt.Fprintf(out, "Saved %s.\n", host.Path())
		_, _ = ghOutput("label", "create", config.DefaultLabel, "--repo", o.repo, "--color", "2da44e", "--description", "Work for codeflower-gardener", "--force")
	}

	// 5. The repository's config.
	contents, err := setup.Files(data)
	if err != nil {
		return err
	}
	var written []string
	for path, text := range contents {
		full := filepath.Join(top, path)
		if _, err := os.Stat(full); err == nil {
			fmt.Fprintf(out, "%s exists: left as it is.\n", path)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			return err
		}
		written = append(written, path)
		fmt.Fprintf(out, "Wrote %s.\n", path)
	}
	if o.filesOnly || o.noPR || len(written) == 0 {
		fmt.Fprintf(out, "\nCommit %s to the default branch.\n", config.Path)
		return finishInit(ctx, p, host, o, signIn, out)
	}
	branch := "gardener/setup"
	steps := [][]string{{"switch", "-c", branch}, append([]string{"add"}, written...), {"commit", "-m", "Set up codeflower-gardener"}, {"push", "-u", "origin", branch}}
	for _, step := range steps {
		if _, err := gitOutput(top, step...); err != nil {
			return err
		}
	}
	prURL, err := ghOutput("pr", "create", "--repo", o.repo, "--head", branch, "--title", "Set up codeflower-gardener",
		"--body", "Adds codeflower-gardener's config. After merging, label an issue `"+config.DefaultLabel+"` or mention "+config.DefaultTrigger+" on it to try it.")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nOpened %s: merge it.\n", prURL)
	return finishInit(ctx, p, host, o, signIn, out)
}

// finishInit offers the sign-in in the repository's project, when the agent
// is to use one, and says what is left to do. It comes last, after the pull
// request, because the sandbox for it runs until Ctrl-C.
func finishInit(ctx context.Context, p *prompter, host *hostconfig.Config, o initOptions, signIn bool, out io.Writer) error {
	if signIn && host != nil {
		fmt.Fprintln(out)
		n, err := p.choose(o.agent+" uses a sign-in in the repository's project. Sign in now?", []option{
			{Key: "y", Label: "Sign in now", Detail: "in " + o.agent + "'s own terminal UI, here"},
			{Key: "n", Label: "Later", Detail: "with codeflower-gardener login " + o.repo},
		}, 0)
		if err == nil && n == 0 {
			if err := signInAgent(ctx, host, o.repo, o.agent, out); err != nil {
				return fmt.Errorf("%w; try again with codeflower-gardener login %s", err, o.repo)
			}
			fmt.Fprintf(out, "\nIf the sign-in did not work, codeflower-gardener login %s tries again.\n", o.repo)
			signIn = false
		}
	}
	fmt.Fprint(out, nextSteps(o.repo, signIn))
	return nil
}

func nextSteps(repo string, signIn bool) string {
	var b strings.Builder
	b.WriteString("\nThen, on this machine:\n")
	step := 1
	if signIn {
		fmt.Fprintf(&b, "  %d. codeflower-gardener login %s    (sign the agent in)\n", step, repo)
		step++
	}
	fmt.Fprintf(&b, "  %d. start the tunnel (or proxy) to the listen address, then: codeflower-gardener serve\n", step)
	fmt.Fprintf(&b, "  %d. codeflower-gardener doctor    (checks everything)\n", step+1)
	return b.String()
}

// loadOrNewHost reads serve.yml, or starts one.
func loadOrNewHost(file string) (*hostconfig.Config, error) {
	if _, err := os.Stat(file); err == nil {
		return hostconfig.Load(file)
	}
	host := &hostconfig.Config{}
	host.SetPath(file)
	return host, nil
}

// chooseApp reuses the App serve.yml names, pointing its webhook at hookURL,
// or creates one.
func chooseApp(ctx context.Context, o initOptions, host *hostconfig.Config, owner, hookURL string, out io.Writer) (*appauth.App, string, string, error) {
	if host.App.ID != 0 {
		key, err := os.ReadFile(host.KeyFile())
		if err != nil {
			return nil, "", "", fmt.Errorf("the App's key: %w", err)
		}
		app := &appauth.App{ID: host.App.ID, Key: key, API: o.apiBase}
		identity, err := app.Describe(ctx)
		if err != nil {
			return nil, "", "", err
		}
		if hook, err := app.Hook(ctx); err == nil && hook.URL != hookURL {
			if err := app.SetHookURL(ctx, hookURL); err != nil {
				return nil, "", "", fmt.Errorf("pointing the App's webhook at %s: %w", hookURL, err)
			}
			fmt.Fprintf(out, "Pointed the App's webhook at %s.\n", hookURL)
		}
		fmt.Fprintf(out, "Using the App %s from %s.\n", identity.Slug, host.Path())
		return app, identity.Slug, identity.HTMLURL, nil
	}
	name := o.appName
	if name == "" {
		name = setup.DefaultAppName(firstNonEmpty(o.org, owner))
	}
	fmt.Fprintf(out, "Creating the App %q: confirm it on GitHub (you can rename it there).\n", name)
	created, err := setup.CreateApp(ctx, name, o.org, hookURL, o.apiBase, o.webBase, func(url string) {
		fmt.Fprintf(out, "If no browser opens, open %s\n", url)
		openBrowser(url)
	})
	if err != nil {
		return nil, "", "", err
	}
	section, err := setup.SaveApp(created, filepath.Dir(host.Path()))
	if err != nil {
		return nil, "", "", err
	}
	host.App = section
	fmt.Fprintf(out, "Created %s (id %d); its key and webhook secret are in %s.\n", created.Slug, created.ID, filepath.Join(filepath.Dir(host.Path()), "apps"))
	return &appauth.App{ID: created.ID, Key: []byte(created.PEM), API: o.apiBase}, created.Slug, created.HTMLURL, nil
}

// keySources say where each agent's API key comes from.
var keySources = map[string]string{
	"claude":      "console.anthropic.com",
	"codex":       "platform.openai.com",
	"dsh":         "platform.deepseek.com",
	"antigravity": "aistudio.google.com",
	// Fine-grained, with only the Copilot Requests permission.
	"copilot": "github.com/settings/personal-access-tokens/new (fine-grained, Copilot Requests)",
}

// providerKeySources are where OpenCode's providers that code flower keeps
// the keys of give them out.
var providerKeySources = map[string]string{
	"openrouter": "openrouter.ai/settings/keys",
	"anthropic":  "console.anthropic.com",
	"openai":     "platform.openai.com",
	"deepseek":   "platform.deepseek.com",
	"opencode":   "opencode.ai/auth (OpenCode Zen)",
	"google":     "aistudio.google.com",
}

// askEndpoint asks what the key of an agent without one provider is for:
// dsh's DeepSeek or an endpoint of the user's own, OpenCode's provider or an
// endpoint of the user's own, Copilot's GitHub token (none in host.Agents),
// provider or endpoint of the user's own, and sets host.Agents. signIn:
// OpenCode is to use a sign-in in the project instead.
func askEndpoint(agent string, host *hostconfig.Config, p *prompter) (signIn bool, err error) {
	own := option{Key: "e", Label: "An OpenAI-compatible endpoint of your own",
		Detail: "vLLM, Open WebUI, LiteLLM, …: its URL, such as https://llm.example.org/v1"}
	var options []option
	var providers []string
	switch agent {
	case "dsh":
		options = []option{{Key: "d", Label: "DeepSeek", Detail: "an API key from " + keySources["dsh"]}}
		providers = []string{""}
	case "copilot":
		options = []option{{Key: "g", Label: "GitHub", Detail: "a Copilot plan, by a GitHub token or a sign-in; " + preflight.SignInTerms["copilot"]}}
		providers = []string{""}
		for _, provider := range hostconfig.CopilotProviders {
			options = append(options, option{Key: provider, Label: provider, Detail: "an API key from " + providerKeySources[provider]})
			providers = append(providers, provider)
		}
	case "pi":
		for _, provider := range hostconfig.PiProviders {
			options = append(options, option{Key: provider, Label: provider, Detail: "an API key from " + providerKeySources[provider]})
			providers = append(providers, provider)
		}
	default:
		for _, provider := range []string{"openrouter", "anthropic", "openai", "deepseek", "opencode"} {
			options = append(options, option{Key: provider, Label: provider, Detail: "an API key from " + providerKeySources[provider]})
			providers = append(providers, provider)
		}
	}
	options = append(options, own)
	if agent == "opencode" {
		options = append(options, option{Key: "s", Label: "Sign-in in the repository's project",
			Detail: "in OpenCode's terminal UI; stored in the project, where the agent can read it: avoid on public repositories"})
	}
	if agent == "pi" {
		options = append(options, option{Key: "s", Label: "Sign-in in the repository's project",
			Detail: "pi's /login in its terminal UI: another provider's key, or an account; stored in the project, where the agent can read it: avoid on public repositories; " + preflight.SignInTerms["pi"]})
	}
	n, err := p.choose("What is "+agent+"'s key for?", options, 0)
	if err != nil {
		return false, err
	}
	if host.Agents == nil {
		host.Agents = map[string]hostconfig.Endpoint{}
	}
	switch {
	case n < len(providers) && providers[n] == "":
		delete(host.Agents, agent)
	case n < len(providers):
		host.Agents[agent] = hostconfig.Endpoint{Provider: providers[n]}
	case n == len(providers):
		endpoint := hostconfig.Endpoint{BaseURL: p.ask("Its URL", "")}
		if models := p.ask("Its models, separated by commas (empty: those it lists)", ""); models != "" {
			for _, model := range strings.Split(models, ",") {
				endpoint.Models = append(endpoint.Models, strings.TrimSpace(model))
			}
		}
		if err := hostconfig.CheckEndpoint(agent, endpoint); err != nil {
			return false, err
		}
		host.Agents[agent] = endpoint
	default:
		delete(host.Agents, agent)
		fmt.Fprintln(p.out)
		return true, nil
	}
	fmt.Fprintln(p.out)
	return false, nil
}

// askCredential asks how the agent signs in: an API key (or, for claude, a
// subscription token), checked with the provider and kept in secrets.env, or
// the repository's project (true: init offers that sign-in at its end, and
// `codeflower-gardener login` does it later). For dsh and OpenCode it first
// asks what the key is for (askEndpoint), which goes into serve.yml.
func askCredential(ctx context.Context, agent string, host *hostconfig.Config, p *prompter) (bool, error) {
	if baseURL, provider := hostconfig.TakesEndpoint(agent); baseURL || provider {
		if signIn, err := askEndpoint(agent, host, p); err != nil || signIn {
			return signIn, err
		}
	}
	endpoint := host.Agents[agent]
	described := &preflight.Checker{AgentEndpoints: host.Agents}
	credentials := described.Credentials(agent)
	secrets, err := hostconfig.ReadSecrets(host.SecretsFile())
	if err != nil {
		return false, err
	}
	for _, credential := range credentials {
		if secrets[credential.Variable] != "" {
			fmt.Fprintf(p.out, "%s has %s already.\n\n", host.SecretsFile(), credential.Variable)
			return false, nil
		}
	}
	// Where each credential ends up, since an agent that a prompt injection
	// takes over can read what is in its sandbox.
	source := "from " + keySources[agent]
	switch {
	case endpoint.BaseURL != "":
		source = "for " + endpoint.BaseURL
	case endpoint.Provider != "":
		source = "from " + providerKeySources[endpoint.Provider]
	}
	keyDetail := source + "; in secrets.env, and in the sandbox, where the agent can read it"
	if described.KeptOutsideSandbox(agent) {
		keyDetail = "recommended: " + source + ", with a spending limit; code flower keeps it outside the sandbox"
	}
	keyLabel := "API key"
	if credentials[0].Kind == "oauth_token" {
		keyLabel = "GitHub token"
	}
	options := []option{{Key: "k", Label: keyLabel + " (" + credentials[0].Variable + ")", Detail: keyDetail}}
	keys := []preflight.Credential{credentials[0]}
	if agent == "claude" {
		options = append(options, option{Key: "t", Label: "Subscription token (" + credentials[1].Variable + ")",
			Detail: "from `claude setup-token`; stored in the project, where the agent can read it"})
		keys = append(keys, credentials[1])
	}
	signInLabel, signInDetail := "Sign-in in the repository's project",
		"in "+agent+"'s terminal UI; stored in the project with a refresh token: avoid on public repositories"
	if endpoint.BaseURL != "" {
		signInLabel, signInDetail = "No key", "the endpoint takes none"
	}
	if terms := preflight.SignInTerms[agent]; terms != "" {
		signInDetail += "; " + terms
	}
	options = append(options, option{Key: "s", Label: signInLabel, Detail: signInDetail})
	n, err := p.choose("How does "+agent+" sign in?", options, 0)
	if err != nil {
		return false, err
	}
	if n == len(keys) {
		fmt.Fprintln(p.out)
		return endpoint.BaseURL == "", nil
	}
	choice := keys[n]
	value := os.Getenv(choice.Variable)
	if value != "" {
		fmt.Fprintf(p.out, "Using %s from the environment.\n", choice.Variable)
	} else if value, err = p.secret(choice.Variable); err != nil {
		return false, err
	}
	if value == "" {
		return false, fmt.Errorf("no %s given", choice.Variable)
	}
	checker := &preflight.Checker{AgentEndpoints: host.Agents, Getenv: func(name string) string {
		if name == choice.Variable {
			return value
		}
		return ""
	}}
	result := checker.Check(ctx, agent)
	fmt.Fprintf(p.out, "%s: %s.\n", agent, result.Message)
	if !result.OK {
		return false, errors.New(result.Message)
	}
	if err := hostconfig.SetSecret(host.SecretsFile(), choice.Variable, value); err != nil {
		return false, err
	}
	fmt.Fprintf(p.out, "Saved %s in %s.\n\n", choice.Variable, host.SecretsFile())
	return false, nil
}

func gitOutput(directory string, args ...string) (string, error) {
	command := exec.Command("git", args...)
	command.Dir = directory
	data, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}

func ghOutput(args ...string) (string, error) {
	command := exec.Command("gh", args...)
	data, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("gh %s: %v: %s", args[0], err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}

var remotePattern = regexp.MustCompile(`github\.com[:/]([^/\s]+/[^/\s]+?)(\.git)?/?$`)

// repoFromGit reads OWNER/NAME from the origin remote of the checkout around
// a folder.
func repoFromGit(directory string) string {
	remote, err := gitOutput(directory, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	if match := remotePattern.FindStringSubmatch(remote); match != nil {
		return match[1]
	}
	return ""
}

func openBrowser(url string) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", url)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	_ = command.Start()
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
