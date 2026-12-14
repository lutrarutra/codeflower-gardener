// Package access decides who may start issue and reply runs, and counts runs
// against the limits from the gardener's own comments, without saved state.
package access

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
)

// API is what access needs from GitHub.
type API interface {
	Permission(ctx context.Context, login string) (string, error)
	Comments(ctx context.Context, number int) ([]github.Comment, error)
	RecentComments(ctx context.Context, since time.Time) ([]github.Comment, error)
}

// rank orders roles; read and none rank below every role access may require.
var rank = map[string]int{"none": 0, "read": 1, "triage": 2, "write": 3, "maintain": 4, "admin": 5}

// AtLeast reports whether a role reaches the required one.
func AtLeast(role, required string) bool { return rank[role] >= rank[required] }

// Decision is the outcome of an access check.
type Decision struct {
	Allowed bool
	// Role is the sender's role in the repository.
	Role string
	// Explain is set when the sender should be told why nothing happens: they
	// are a collaborator, just not one the rules allow. Outsiders are not
	// answered, so the gardener cannot be used to spam a repository.
	Explain string
}

// Check decides whether a user may start a run under rules.
func Check(ctx context.Context, api API, user github.User, rules config.Access, what string) (Decision, error) {
	if user.IsBot() {
		return Decision{Role: "bot"}, nil
	}
	role, err := api.Permission(ctx, user.Login)
	if err != nil {
		return Decision{}, fmt.Errorf("reading @%s's permission: %w", user.Login, err)
	}
	decision := Decision{Role: role}
	collaborator := AtLeast(role, "triage")
	if len(rules.Users) > 0 && !slices.ContainsFunc(rules.Users, func(login string) bool { return strings.EqualFold(login, user.Login) }) {
		if collaborator {
			decision.Explain = fmt.Sprintf("@%s, only %s can start %s here (`access.users` in `%s`).", user.Login, listUsers(rules.Users), what, config.Path)
		}
		return decision, nil
	}
	required := requiredRole(rules.Permission)
	if !AtLeast(role, required) {
		if collaborator {
			decision.Explain = fmt.Sprintf("@%s, starting %s needs the %s role or higher here; you have %s (`access.permission` in `%s`).", user.Login, what, required, role, config.Path)
		}
		return decision, nil
	}
	decision.Allowed = true
	return decision, nil
}

// requiredRole is the role rules ask for, safe when they ask for none (a zero
// config.Access, which config fills in with write) or for one access does not
// know (which config refuses): those rank 0, which would let anyone through.
func requiredRole(permission string) string {
	switch {
	case permission == "":
		return "write"
	case !slices.Contains(config.Permissions, permission):
		return "admin"
	}
	return permission
}

func listUsers(users []string) string {
	quoted := make([]string, len(users))
	for index, user := range users {
		quoted[index] = "@" + user
	}
	return strings.Join(quoted, ", ")
}

// IsGardener reports whether a comment was written by the gardener: by the
// bot login when it is known, else by any bot.
func IsGardener(user github.User, bot string) bool {
	if bot != "" {
		return strings.EqualFold(user.Login, bot)
	}
	return user.IsBot()
}

// acks counts the gardener's answers to requests (one per run) in comments.
func acks(comments []github.Comment, bot string) int {
	count := 0
	for _, comment := range comments {
		if !IsGardener(comment.User, bot) {
			continue
		}
		if m, ok := marker.Find(comment.Body); ok && m.Kind == "ack" {
			count++
		}
	}
	return count
}

// Limit says whether a new run on a thread stays within the limits; the
// message explains which one it would break.
func Limit(ctx context.Context, api API, limits config.Limits, thread int, bot string, now time.Time) (bool, string, error) {
	if limits.RunsPerThread > 0 && thread > 0 {
		comments, err := api.Comments(ctx, thread)
		if err != nil {
			return false, "", err
		}
		if acks(comments, bot) >= limits.RunsPerThread {
			return false, fmt.Sprintf("This thread has reached its limit of %d gardener runs (`limits.runs_per_thread` in `%s`).", limits.RunsPerThread, config.Path), nil
		}
	}
	if limits.RunsPerDay > 0 {
		comments, err := api.RecentComments(ctx, now.Add(-24*time.Hour))
		if err != nil {
			return false, "", err
		}
		recent := comments[:0]
		for _, comment := range comments {
			if comment.CreatedAt.After(now.Add(-24 * time.Hour)) {
				recent = append(recent, comment)
			}
		}
		if acks(recent, bot) >= limits.RunsPerDay {
			return false, fmt.Sprintf("The repository has reached its limit of %d gardener runs in 24 hours (`limits.runs_per_day` in `%s`). Try again later.", limits.RunsPerDay, config.Path), nil
		}
	}
	return true, "", nil
}
