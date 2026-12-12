// Package prompt writes the files an agent reads about an issue or pull
// request, and composes the prompt that names them.
package prompt

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/marker"
)

// Roles looks up people's roles in the repository, once each.
type Roles struct {
	Lookup func(ctx context.Context, login string) (string, error)
	known  map[string]string
}

// Of is a user's role, "bot" for bots, or "unknown" when it cannot be read.
func (r *Roles) Of(ctx context.Context, user github.User) string {
	if user.IsBot() {
		return "bot"
	}
	if r.known == nil {
		r.known = map[string]string{}
	}
	if role, ok := r.known[user.Login]; ok {
		return role
	}
	role := "unknown"
	if r.Lookup != nil {
		if found, err := r.Lookup(ctx, user.Login); err == nil {
			role = found
		}
	}
	r.known[user.Login] = role
	return role
}

// Entry is one message of a discussion.
type Entry struct {
	Author github.User
	At     time.Time
	// What is comment, review (with its state) or review comment.
	What string
	Body string
	// Path, Line and Hunk place a review comment in the diff.
	Path string
	Line int
	Hunk string
}

// CommentEntries turn conversation comments into entries.
func CommentEntries(comments []github.Comment, skip int64) []Entry {
	var entries []Entry
	for _, comment := range comments {
		if comment.ID == skip {
			continue
		}
		entries = append(entries, Entry{Author: comment.User, At: comment.CreatedAt, What: "comment", Body: comment.Body})
	}
	return entries
}

// ReviewEntries turn reviews and their diff comments into entries.
func ReviewEntries(reviews []github.Review, comments []github.ReviewComment) []Entry {
	var entries []Entry
	for _, review := range reviews {
		if strings.TrimSpace(review.Body) == "" && review.State == "COMMENTED" {
			continue // only the container of diff comments
		}
		entries = append(entries, Entry{Author: review.User, At: review.SubmittedAt, What: "review (" + strings.ToLower(strings.ReplaceAll(review.State, "_", " ")) + ")", Body: review.Body})
	}
	for _, comment := range comments {
		entries = append(entries, reviewCommentEntry(comment))
	}
	return entries
}

func reviewCommentEntry(comment github.ReviewComment) Entry {
	line := 0
	if comment.Line != nil {
		line = *comment.Line
	} else if comment.OriginalLine != nil {
		line = *comment.OriginalLine
	}
	return Entry{Author: comment.User, At: comment.CreatedAt, What: "review comment", Body: comment.Body, Path: comment.Path, Line: line, Hunk: comment.DiffHunk}
}

// RenderThread writes a discussion as Markdown, oldest first, each message
// with its author and their role, review comments with their place in the
// diff. The gardener's own markers are left out.
func RenderThread(ctx context.Context, title string, entries []Entry, roles *Roles) string {
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].At.Before(entries[j].At) })
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	if len(entries) == 0 {
		b.WriteString("(no messages yet)\n")
	}
	for _, entry := range entries {
		fmt.Fprintf(&b, "## @%s (%s), %s, %s\n\n", entry.Author.Login, roles.Of(ctx, entry.Author), entry.What, entry.At.UTC().Format("2006-01-02 15:04 UTC"))
		if entry.Path != "" {
			if entry.Line > 0 {
				fmt.Fprintf(&b, "On `%s:%d`:\n\n", entry.Path, entry.Line)
			} else {
				fmt.Fprintf(&b, "On `%s`:\n\n", entry.Path)
			}
			if entry.Hunk != "" {
				fmt.Fprintf(&b, "```diff\n%s\n```\n\n", strings.TrimRight(entry.Hunk, "\n"))
			}
		}
		body := marker.Strip(entry.Body)
		if body == "" {
			body = "(no text)"
		}
		b.WriteString(body + "\n\n")
	}
	return b.String()
}

// RenderIssue writes an issue's title and description with its author.
func RenderIssue(ctx context.Context, issue github.Issue, roles *Roles) string {
	body := strings.TrimSpace(issue.Body)
	if body == "" {
		body = "(no description)"
	}
	return fmt.Sprintf("# Issue #%d: %s\n\nOpened by @%s (%s) on %s.\n\n%s\n", issue.Number, issue.Title, issue.User.Login,
		roles.Of(ctx, issue.User), issue.CreatedAt.UTC().Format("2006-01-02"), body)
}

// RenderPR writes a pull request's title and description.
func RenderPR(pr github.PullRequest) string {
	body := marker.Strip(pr.Body)
	if body == "" {
		body = "(no description)"
	}
	return fmt.Sprintf("# Pull request #%d: %s\n\nBranch `%s` into `%s`.\n\n%s\n", pr.Number, pr.Title, pr.Head.Ref, pr.Base.Ref, body)
}

// RenderRequest writes what was asked: a comment, or a review with its diff
// comments.
func RenderRequest(ctx context.Context, author github.User, body string, comments []github.ReviewComment, roles *Roles) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Request from @%s (%s)\n\n", author.Login, roles.Of(ctx, author))
	if text := strings.TrimSpace(body); text != "" {
		b.WriteString(text + "\n\n")
	}
	for _, comment := range comments {
		entry := reviewCommentEntry(comment)
		fmt.Fprintf(&b, "## On `%s", entry.Path)
		if entry.Line > 0 {
			fmt.Fprintf(&b, ":%d", entry.Line)
		}
		b.WriteString("`\n\n")
		if entry.Hunk != "" {
			fmt.Fprintf(&b, "```diff\n%s\n```\n\n", strings.TrimRight(entry.Hunk, "\n"))
		}
		b.WriteString(strings.TrimSpace(entry.Body) + "\n\n")
	}
	return b.String()
}

// WriteFiles writes context files into a folder.
func WriteFiles(directory string, files map[string]string) error {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}
