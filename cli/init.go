package cli

import (
	"bufio"
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/setup"
)

type initOptions struct {
	repo, org, agent, appName string
	appID                     int64
	appKey                    string
	filesOnly, noPR, yes      bool
	apiBase, webBase          string
}

func initCommand(version string) *cobra.Command {
	var o initOptions
	command := &cobra.Command{
		Use:   "init",
		Short: "Set up the gardener in this repository",
		Long: `Set up the gardener in the repository of the current folder:

  1. create the gardener's GitHub App (two clicks in the browser), or reuse
     one made before, and check that it is installed on the repository;
  2. ask for the agent and its credential, and check the credential;
  3. save the App and the credential as the repository's Actions secrets
     (with gh, as a repository admin);
  4. write .github/codeflower-gardener.yml and .github/workflows/gardener.yml
     on a branch and open a pull request with them.

--files-only writes the two files and does nothing else.`,
		RunE: func(command *cobra.Command, _ []string) error {
			return runInit(command.Context(), o, version, command.InOrStdin(), command.OutOrStdout())
		},
	}
	command.Flags().StringVar(&o.repo, "repo", "", "the repository, OWNER/NAME (default: from git)")
	command.Flags().StringVar(&o.org, "org", "", "create the App for this organization instead of your account")
	command.Flags().StringVar(&o.appName, "app-name", "", "the new App's name (default OWNER-gardener)")
	command.Flags().Int64Var(&o.appID, "app-id", 0, "use this App instead of creating one (with --app-key)")
	command.Flags().StringVar(&o.appKey, "app-key", "", "the App's private key file (.pem)")
	command.Flags().StringVar(&o.agent, "agent", "", "the agent: "+strings.Join(config.Agents, ", "))
	command.Flags().BoolVar(&o.filesOnly, "files-only", false, "only write the config and the workflow")
	command.Flags().BoolVar(&o.noPR, "no-pr", false, "write the files but do not commit them or open a pull request")
	command.Flags().StringVar(&o.apiBase, "api-url", env("GITHUB_API_URL", "https://api.github.com"), "GitHub's API")
	command.Flags().StringVar(&o.webBase, "web-url", env("GITHUB_SERVER_URL", "https://github.com"), "GitHub's site")
	_ = command.Flags().MarkHidden("api-url")
	_ = command.Flags().MarkHidden("web-url")
	return command
}

func runInit(ctx context.Context, o initOptions, version string, stdin io.Reader, out io.Writer) error {
	reader := bufio.NewReader(stdin)
	ask := func(question, fallback string) string {
		fmt.Fprintf(out, "%s", question)
		if fallback != "" {
			fmt.Fprintf(out, " [%s]", fallback)
		}
		fmt.Fprint(out, ": ")
		line, _ := reader.ReadString('\n')
		if line = strings.TrimSpace(line); line == "" {
			return fallback
		}
		return line
	}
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
	fmt.Fprintf(out, "Setting up codeflower-gardener in %s.\n\n", o.repo)

	if o.agent == "" {
		o.agent = ask("Agent ("+strings.Join(config.Agents, ", ")+")", "claude")
	}
	if !contains(config.Agents, o.agent) {
		return fmt.Errorf("agent %q: choose one of %s", o.agent, strings.Join(config.Agents, ", "))
	}
	data := setup.FileData{Agent: o.agent, Trigger: config.DefaultTrigger, Label: config.DefaultLabel, Minute: minuteFor(o.repo), Major: majorVersion(version)}

	if !o.filesOnly {
		if _, err := exec.LookPath("gh"); err != nil {
			return fmt.Errorf("init needs the GitHub CLI (gh), signed in as an admin of %s; or use --files-only and set the secrets by hand (see the README)", o.repo)
		}
		admin, err := ghOutput("api", "repos/"+o.repo, "--jq", ".permissions.admin")
		if err != nil {
			return fmt.Errorf("gh cannot read %s: %w", o.repo, err)
		}
		if admin != "true" {
			return fmt.Errorf("setting %s's secrets needs an admin of the repository", o.repo)
		}

		// 1. The App.
		app, err := chooseApp(ctx, o, owner, ask, out)
		if err != nil {
			return err
		}
		for {
			installed, granted, err := setup.Installation(ctx, o.apiBase, o.repo, app.ID, []byte(app.PEM))
			if err != nil {
				return fmt.Errorf("checking the App's installation: %w", err)
			}
			if installed {
				if missing := setup.MissingPermissions(granted); len(missing) > 0 {
					return fmt.Errorf("the App's installation lacks %s: accept its new permissions in the repository's Settings → GitHub Apps", strings.Join(missing, ", "))
				}
				fmt.Fprintf(out, "The App %s is installed on %s.\n\n", app.Slug, o.repo)
				break
			}
			install := app.HTMLURL + "/installations/new"
			fmt.Fprintf(out, "Install the App on %s: %s\n", o.repo, install)
			openBrowser(install)
			if answer := ask("Press Enter when it is installed (q to stop)", ""); answer == "q" {
				return fmt.Errorf("stopped before the App was installed")
			}
		}

		// 2. The agent's credential.
		credential, value, err := askCredential(ctx, o.agent, ask, reader, out)
		if err != nil {
			return err
		}

		// 3. Secrets.
		fmt.Fprintln(out, "Saving the repository's Actions secrets…")
		if app.ClientID == "" {
			return fmt.Errorf("GitHub did not give the App's client ID")
		}
		if _, err := ghInput("", "variable", "set", "GARDENER_CLIENT_ID", "--repo", o.repo, "--body", app.ClientID); err != nil {
			return err
		}
		if _, err := ghInput(app.PEM, "secret", "set", "GARDENER_APP_KEY", "--repo", o.repo); err != nil {
			return err
		}
		if _, err := ghInput(value, "secret", "set", credential, "--repo", o.repo); err != nil {
			return err
		}
		_, _ = ghOutput("label", "create", config.DefaultLabel, "--repo", o.repo, "--color", "2da44e", "--description", "Work for codeflower-gardener", "--force")
		fmt.Fprintf(out, "Saved GARDENER_CLIENT_ID (variable), GARDENER_APP_KEY and %s.\n\n", credential)
	}

	// 4. The files.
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
		fmt.Fprintln(out, "\nCommit the files to the default branch, then run the gardener workflow with the task doctor to check the setup.")
		return nil
	}
	branch := "gardener/setup"
	steps := [][]string{{"switch", "-c", branch}, append([]string{"add"}, written...), {"commit", "-m", "Set up codeflower-gardener"}, {"push", "-u", "origin", branch}}
	for _, step := range steps {
		if _, err := gitOutput(top, step...); err != nil {
			return err
		}
	}
	url, err := ghOutput("pr", "create", "--repo", o.repo, "--head", branch, "--title", "Set up codeflower-gardener",
		"--body", "Adds codeflower-gardener's config and workflow. After merging, run the gardener workflow with the task `doctor` (Actions → gardener → Run workflow) to check the setup, then label an issue `"+config.DefaultLabel+"` to try it.")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nOpened %s\nMerge it, then run the gardener workflow with the task doctor to check the setup.\n", url)
	return nil
}

func chooseApp(ctx context.Context, o initOptions, owner string, ask func(string, string) string, out io.Writer) (setup.App, error) {
	if o.appID != 0 {
		if o.appKey == "" {
			return setup.App{}, fmt.Errorf("--app-id needs --app-key")
		}
		key, err := os.ReadFile(o.appKey)
		if err != nil {
			return setup.App{}, err
		}
		return setup.Describe(ctx, o.apiBase, o.appID, key)
	}
	saved, _ := setup.SavedApps()
	if len(saved) > 0 {
		fmt.Fprintln(out, "Apps you created with init before:")
		for index, app := range saved {
			fmt.Fprintf(out, "  %d. %s (id %d)\n", index+1, app.Slug, app.ID)
		}
		choice := ask("Use one (number), or n for a new App", "1")
		if number, err := strconv.Atoi(choice); err == nil && number >= 1 && number <= len(saved) {
			return saved[number-1], nil
		}
	}
	name := o.appName
	if name == "" {
		name = setup.DefaultAppName(firstNonEmpty(o.org, owner))
	}
	fmt.Fprintf(out, "Creating the App %q: confirm it on GitHub (you can rename it there).\n", name)
	app, err := setup.CreateApp(ctx, name, o.org, o.apiBase, o.webBase, func(url string) {
		fmt.Fprintf(out, "If no browser opens, open %s\n", url)
		openBrowser(url)
	})
	if err != nil {
		return setup.App{}, err
	}
	path, err := setup.SaveApp(app)
	if err != nil {
		return setup.App{}, err
	}
	fmt.Fprintf(out, "Created %s (id %d); its key is in %s.\n", app.Slug, app.ID, path)
	return app, nil
}

// askCredential asks for the agent's secret (or takes it from the
// environment) and checks it with the provider before anything is saved.
func askCredential(ctx context.Context, agent string, ask func(string, string) string, reader *bufio.Reader, out io.Writer) (string, string, error) {
	credentials := preflight.Credentials[agent]
	choice := credentials[0]
	if len(credentials) > 1 && agent == "claude" {
		answer := ask("Claude Code: sign in with an API key (k) or a subscription token from `claude setup-token` (s)", "k")
		if strings.HasPrefix(strings.ToLower(answer), "s") {
			choice = credentials[1]
		}
	}
	value := os.Getenv(choice.Variable)
	if value != "" {
		fmt.Fprintf(out, "Using %s from the environment.\n", choice.Variable)
	} else {
		fmt.Fprintf(out, "%s (hidden): ", choice.Variable)
		if term.IsTerminal(int(os.Stdin.Fd())) {
			data, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(out)
			if err != nil {
				return "", "", err
			}
			value = string(data)
		} else {
			line, _ := reader.ReadString('\n')
			value = line
		}
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", fmt.Errorf("no %s given", choice.Variable)
	}
	checker := &preflight.Checker{Getenv: func(name string) string {
		if name == choice.Variable {
			return value
		}
		return ""
	}}
	result := checker.Check(ctx, agent)
	fmt.Fprintf(out, "%s: %s.\n\n", agent, result.Message)
	if !result.OK {
		return "", "", fmt.Errorf("%s", result.Message)
	}
	return choice.Variable, value, nil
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

func ghOutput(args ...string) (string, error) { return ghInput("", args...) }

func ghInput(input string, args ...string) (string, error) {
	command := exec.Command("gh", args...)
	if input != "" {
		command.Stdin = strings.NewReader(input)
	}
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

// minuteFor spreads repositories over the hour.
func minuteFor(repo string) int {
	hash := fnv.New32a()
	hash.Write([]byte(repo))
	return 5 + int(hash.Sum32()%50)
}

func majorVersion(version string) string {
	if match := regexp.MustCompile(`^v(\d+)\.`).FindStringSubmatch(version); match != nil {
		return "v" + match[1]
	}
	return "v0"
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
