// Package cli is the codeflower-gardener command: init to set it up, serve to
// run it, and run, status, login, doctor and validate around it.
package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
)

// New is the root command.
func New(version string) *cobra.Command {
	root := &cobra.Command{
		Use:   "codeflower-gardener",
		Short: "Coding agents on your GitHub repositories, run on your own machine",
		Long: `codeflower-gardener runs coding agents on GitHub repositories from your own
machine: scheduled tasks from each repository's .github/codeflower-gardener.yml,
issues labelled for it, and follow-ups asked for with a mention. Every issue and
every scheduled run is a chat in the repository's code flower project; a mention
on the issue or its pull request continues that chat, so the agent keeps its
context. The agent works in the code flower sandbox; the gardener pushes its
changes and opens the pull request.

Set it up with "codeflower-gardener init" in a repository's checkout, then
keep "codeflower-gardener serve" running, behind an address GitHub's webhooks
reach.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	var configPath string
	root.PersistentFlags().StringVar(&configPath, "config", "", "the gardener's settings (default "+defaultConfigText()+")")
	path := func() (string, error) {
		if configPath != "" {
			return configPath, nil
		}
		return hostconfig.DefaultPath()
	}
	root.AddCommand(initCommand(path), serveCommand(path), runCommand(path), statusCommand(path),
		loginCommand(path), doctorCommand(path), validateCommand(), updateCommand(version, path))
	return root
}

func defaultConfigText() string {
	path, err := hostconfig.DefaultPath()
	if err != nil {
		return hostconfig.FileName + " in your config folder"
	}
	if home, err := os.UserHomeDir(); err == nil {
		if relative, ok := strings.CutPrefix(path, home); ok {
			return "~" + relative
		}
	}
	return path
}

func validateCommand() *cobra.Command {
	var repo string
	command := &cobra.Command{
		Use:   "validate [FILE]",
		Short: "Check a repository's config and show what each run would use",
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
				fmt.Fprintf(out, "pull requests: %s on the gardener's pull requests continues their chat, with its agent and model%s; %s\n", cfg.TriggerPhrase(), replyText(cfg), accessText(cfg.ReplyAccess()))
			} else {
				fmt.Fprintln(out, "pull requests: off")
			}
			if cfg.Limits.Concurrent > 0 {
				fmt.Fprintf(out, "at most %d run(s) of this repository at once\n", cfg.Limits.Concurrent)
			}
			return nil
		},
	}
	command.Flags().StringVar(&repo, "repo", "", "the repository, OWNER/NAME, for the tasks' slots (default: from git)")
	return command
}

func settingsText(s config.Settings) string {
	text := s.Agent
	if s.Model != "" {
		text += " " + s.Model
	}
	if s.Effort != "" {
		text += ", effort " + s.Effort
	}
	text += fmt.Sprintf(", %d rounds, timeout %s", s.MaxRounds, time.Duration(s.Timeout))
	if s.Isolated() {
		text += ", isolated network"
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
