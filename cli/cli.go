// Package cli is the codeflower-gardener command: the steps of the reusable
// workflow (plan, check, agent, publish), and validate and init for people
// setting it up.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lutrarutra/codeflower-gardener/internal/agentrun"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/plan"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/publish"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// New is the root command.
func New(version string) *cobra.Command {
	root := &cobra.Command{
		Use:   "codeflower-gardener",
		Short: "Scheduled and conversational agent runs for a GitHub repository",
		Long: `codeflower-gardener runs coding agents on a GitHub repository from GitHub Actions:
scheduled tasks from .github/codeflower-gardener.yml, issues labelled for it, and
follow-ups asked for on its pull requests. The agent works in the code flower
sandbox; the gardener pushes its changes and opens the pull request.

Set it up in a repository with "codeflower-gardener init". The other commands
are the steps of the reusable workflow.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(planCommand(), checkCommand(), agentCommand(), publishCommand(), validateCommand(), initCommand(version))
	return root
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// token is the App's installation token.
func token() (string, error) {
	for _, name := range []string{"GARDENER_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if value := os.Getenv(name); value != "" {
			return value, nil
		}
	}
	return "", errors.New("no GitHub token: set GARDENER_TOKEN")
}

func runURL() string {
	server, repo, id := os.Getenv("GITHUB_SERVER_URL"), os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_RUN_ID")
	if server == "" || repo == "" || id == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/actions/runs/%s", server, repo, id)
}

// setOutput appends a step output (GITHUB_OUTPUT).
func setOutput(name, value string) error {
	path := os.Getenv("GITHUB_OUTPUT")
	if path == "" {
		fmt.Printf("%s=%s\n", name, value)
		return nil
	}
	return appendFile(path, fmt.Sprintf("%s<<GARDENER_EOF\n%s\nGARDENER_EOF\n", name, value))
}

// summary appends Markdown to the job summary (GITHUB_STEP_SUMMARY).
func summary(text string) {
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		_ = appendFile(path, text+"\n")
	}
}

func appendFile(path, text string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.WriteString(file, text)
	return err
}

// annotate prints a workflow error annotation.
func annotate(message string) {
	fmt.Fprintf(os.Stderr, "::error::%s\n", strings.ReplaceAll(message, "\n", "%0A"))
}

func checker() *preflight.Checker { return &preflight.Checker{Getenv: os.Getenv} }

func planCommand() *cobra.Command {
	var eventName, eventPath, task, out, bot, repo string
	command := &cobra.Command{
		Use:   "plan",
		Short: "Decide the runs for the workflow's event (the plan job)",
		Long: `Read the event and the config from the default branch, and write a folder
per run (run.json, the prompt's source, the context files) to --out. Sets the
step outputs runs (the job matrix, JSON) and any (true when there are runs).
A scheduled or dispatched task that cannot start is a problem: in Actions
the step output problems says what it is (the workflow fails the job after
uploading the runs that can go ahead); elsewhere the command fails.`,
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			tokenValue, err := token()
			if err != nil {
				return err
			}
			e, err := event.Read(eventName, eventPath, task)
			if err != nil {
				return err
			}
			planner := &plan.Planner{
				API: github.New(repo, tokenValue), Repo: repo, Bot: bot, RunURL: runURL(), Out: out,
				Checker: checker(), Now: time.Now, Log: os.Stderr,
			}
			result, err := planner.Plan(ctx, e)
			if err != nil {
				annotate(err.Error())
				summary("### codeflower-gardener\n\n" + err.Error())
				return err
			}
			matrix := make([]run.Matrix, 0, len(result.Runs))
			for _, r := range result.Runs {
				ref := r.Ref
				if r.Kind == run.KindReply {
					ref = r.HeadSHA
				}
				matrix = append(matrix, run.Matrix{ID: r.ID, Ref: ref, Lock: r.Lock(), Check: r.Check != ""})
			}
			data, _ := json.Marshal(matrix)
			if err := setOutput("runs", string(data)); err != nil {
				return err
			}
			if err := setOutput("any", fmt.Sprint(len(matrix) > 0)); err != nil {
				return err
			}
			text := "### codeflower-gardener plan\n\n"
			for _, note := range result.Notes {
				text += "- " + note + "\n"
			}
			for _, failure := range result.Failures {
				text += "- ❌ " + failure + "\n"
				annotate(failure)
			}
			summary(text)
			if len(result.Failures) == 0 {
				return nil
			}
			problems := fmt.Sprintf("%d problem(s): %s", len(result.Failures), strings.Join(result.Failures, "; "))
			// In Actions the job fails in a later step, after the runs that can
			// go ahead are uploaded.
			if os.Getenv("GITHUB_OUTPUT") != "" {
				return setOutput("problems", problems)
			}
			return errors.New(problems)
		},
	}
	command.Flags().StringVar(&eventName, "event-name", os.Getenv("GITHUB_EVENT_NAME"), "the event's name")
	command.Flags().StringVar(&eventPath, "event-path", os.Getenv("GITHUB_EVENT_PATH"), "the event's payload file")
	command.Flags().StringVar(&task, "task", "", "the task a dispatch names (or doctor)")
	command.Flags().StringVar(&out, "out", "gardener-plan", "folder for the runs")
	command.Flags().StringVar(&bot, "bot", "", "the gardener's login, APP-SLUG[bot]")
	command.Flags().StringVar(&repo, "repo", os.Getenv("GITHUB_REPOSITORY"), "the repository, OWNER/NAME")
	return command
}

type runFlags struct{ plan, id, repo, result string }

func addRunFlags(command *cobra.Command, flags *runFlags) {
	command.Flags().StringVar(&flags.plan, "plan", "gardener-plan", "the plan's folder")
	command.Flags().StringVar(&flags.id, "run", "", "the run's id")
	command.Flags().StringVar(&flags.repo, "repo-dir", ".", "the repository's checkout")
	command.Flags().StringVar(&flags.result, "result", "gardener-result", "the run's result folder")
	_ = command.MarkFlagRequired("run")
}

func checkCommand() *cobra.Command {
	var flags runFlags
	command := &cobra.Command{
		Use:   "check",
		Short: "Run a task's check before the agent (the agent job)",
		Long: `Run the task's check command in the checkout, without secrets. Sets the step
output skip (true when there is nothing to do) and target (the check's last
line of output).`,
		RunE: func(command *cobra.Command, _ []string) error {
			result, err := agentrun.Check(command.Context(), flags.plan, flags.id, abs(flags.repo), flags.result, os.Stderr)
			if err != nil {
				annotate(err.Error())
				return err
			}
			if result.Skip {
				summary(fmt.Sprintf("### %s\n\nSkipped: %s.", flags.id, result.Reason))
				fmt.Fprintln(os.Stderr, "Skipped:", result.Reason)
			}
			if err := setOutput("skip", fmt.Sprint(result.Skip)); err != nil {
				return err
			}
			return setOutput("target", result.Target)
		},
	}
	addRunFlags(command, &flags)
	return command
}

func agentCommand() *cobra.Command {
	var flags runFlags
	var work, codeflower, engine string
	command := &cobra.Command{
		Use:   "agent",
		Short: "Run the agent in the code flower sandbox and collect its changes (the agent job)",
		Long: `Compose the prompt, write codeflower's config (the agent's credential, by
the name of its environment variable) and the network allowlist, run
"codeflower task", and write the result folder: changes.patch, summary.md,
result.json, task-result.json and status.json.`,
		RunE: func(command *cobra.Command, _ []string) error {
			status, err := agentrun.Agent(command.Context(), agentrun.Options{
				PlanDir: flags.plan, ID: flags.id, Repo: abs(flags.repo), Work: abs(work), ResultDir: abs(flags.result),
				Codeflower: codeflower, Engine: engine, Checker: checker(), Stdout: os.Stdout, Stderr: os.Stderr,
			})
			if err != nil {
				annotate(err.Error())
				return err
			}
			summary(fmt.Sprintf("### %s\n\ncodeflower task exited %d; %d file(s) changed.", flags.id, status.Exit, len(status.Files)))
			return nil
		},
	}
	addRunFlags(command, &flags)
	command.Flags().StringVar(&work, "work", "gardener-work", "scratch folder for codeflower's config, project and prompt")
	command.Flags().StringVar(&codeflower, "codeflower", "codeflower", "the codeflower command")
	command.Flags().StringVar(&engine, "engine", "docker", "the container engine")
	return command
}

func publishCommand() *cobra.Command {
	var flags runFlags
	var bot string
	command := &cobra.Command{
		Use:   "publish",
		Short: "Push the agent's changes and write the pull request, issue or answer (the publish job)",
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			tokenValue, err := token()
			if err != nil {
				return err
			}
			r, err := run.Read(flags.plan, flags.id)
			if err != nil {
				return err
			}
			client := github.New(env("GITHUB_REPOSITORY", ""), tokenValue)
			publisher := &publish.Publisher{API: client, Repo: abs(flags.repo), Bot: bot, Log: os.Stderr}
			if bot != "" {
				if user, err := client.User(ctx, bot); err == nil {
					publisher.BotID = user.ID
				}
			}
			outcome, err := publisher.Publish(ctx, r, flags.result)
			if err != nil {
				annotate(err.Error())
				return err
			}
			summary(fmt.Sprintf("### %s\n\n%s", r.ID, outcome.Message))
			fmt.Fprintln(os.Stderr, outcome.Message)
			if outcome.Failed {
				annotate(outcome.Message)
				return errors.New("the run did not finish")
			}
			return nil
		},
	}
	addRunFlags(command, &flags)
	command.Flags().StringVar(&bot, "bot", "", "the gardener's login, APP-SLUG[bot]")
	return command
}

func validateCommand() *cobra.Command {
	var repo string
	command := &cobra.Command{
		Use:   "validate [FILE]",
		Short: "Check a config and show what each run would use",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			path := config.Path
			if len(args) == 1 {
				path = args[0]
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			cfg, err := config.Parse(data)
			if err != nil {
				return err
			}
			if repo == "" {
				repo = repoFromGit(filepath.Dir(path))
			}
			out := command.OutOrStdout()
			fmt.Fprintf(out, "%s is valid.\n\n", path)
			for _, name := range cfg.TaskNames() {
				task := cfg.Tasks[name]
				schedule, _ := config.ParseSchedule(task.Schedule)
				when := schedule.Expression
				if schedule.Alias != "" {
					when = fmt.Sprintf("%s, at `%s` UTC", schedule.Alias, schedule.Slot(repo, name).Expression)
					if repo == "" {
						when = schedule.Alias + " (its slot depends on the repository: pass --repo)"
					}
				}
				fmt.Fprintf(out, "task %s: %s; %s; output %s\n", name, when, settingsText(cfg.TaskSettings(name)), task.TaskOutput())
			}
			if cfg.IssuesEnabled() {
				fmt.Fprintf(out, "issues: label %q or %s; %s; %s\n", cfg.IssueLabel(), cfg.TriggerPhrase(), settingsText(cfg.IssueSettings()), accessText(cfg.IssueAccess()))
			} else {
				fmt.Fprintln(out, "issues: off")
			}
			if cfg.RepliesEnabled() {
				fmt.Fprintf(out, "replies: %s on the gardener's pull requests; the PR's agent and model%s; %s\n", cfg.TriggerPhrase(), replyText(cfg), accessText(cfg.ReplyAccess()))
			} else {
				fmt.Fprintln(out, "replies: off")
			}
			return nil
		},
	}
	command.Flags().StringVar(&repo, "repo", "", "the repository, OWNER/NAME, for the tasks' slots (default: from git)")
	return command
}

func settingsText(s config.Settings) string {
	text := fmt.Sprintf("%s", s.Agent)
	if s.Model != "" {
		text += " " + s.Model
	}
	if s.Effort != "" {
		text += ", effort " + s.Effort
	}
	text += fmt.Sprintf(", %d rounds, timeout %s", s.MaxRounds, time.Duration(s.Timeout))
	if s.OpenNetwork() {
		text += ", open network"
	}
	return text
}

func replyText(cfg *config.Config) string {
	if cfg.Replies == nil {
		return ""
	}
	s := cfg.Replies.Settings
	var parts []string
	if s.Effort != "" {
		parts = append(parts, "effort "+s.Effort)
	}
	if s.MaxRounds > 0 {
		parts = append(parts, fmt.Sprintf("%d rounds", s.MaxRounds))
	}
	if s.Timeout > 0 {
		parts = append(parts, "timeout "+s.Timeout.String())
	}
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}

func accessText(a config.Access) string {
	text := a.Permission + " or higher"
	if len(a.Users) > 0 {
		text += ", only " + strings.Join(a.Users, ", ")
	}
	return text
}

func abs(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		return absolute
	}
	return path
}
