// Package fakegh is an in-memory GitHub for tests: the calls the planner and
// the publisher make.
package fakegh

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
)

// GitHub is one repository's state.
type GitHub struct {
	mu            sync.Mutex
	DefaultBranch string
	// Files are the default branch's files, by path.
	Files            map[string]string
	Roles            map[string]string
	IssuesByNumber   map[int]*github.Issue
	PRs              []*github.PullRequest
	CommentsOn       map[int][]github.Comment
	ReviewsOn        map[int][]github.Review
	ReviewCommentsOn map[int][]github.ReviewComment
	Reactions        []string
	Labels           map[string]bool
	nextID           int64
	Now              time.Time
	// Bot writes the comments it is asked to.
	Bot github.User
}

// New is an empty repository on main.
func New() *GitHub {
	return &GitHub{
		DefaultBranch: "main", Files: map[string]string{}, Roles: map[string]string{},
		IssuesByNumber: map[int]*github.Issue{}, CommentsOn: map[int][]github.Comment{},
		ReviewsOn: map[int][]github.Review{}, ReviewCommentsOn: map[int][]github.ReviewComment{},
		Labels: map[string]bool{}, nextID: 1000, Now: time.Date(2026, 12, 12, 10, 23, 0, 0, time.UTC),
		Bot: github.User{Login: "my-gardener[bot]", Type: "Bot", ID: 42},
	}
}

func notFound(path string) error {
	return &github.Error{Status: http.StatusNotFound, Method: "GET", Path: path, Message: "Not Found"}
}

func (g *GitHub) id() int64 { g.nextID++; return g.nextID }

func (g *GitHub) Repository(context.Context) (github.Repository, error) {
	return github.Repository{DefaultBranch: g.DefaultBranch}, nil
}

func (g *GitHub) File(_ context.Context, path, ref string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	text, ok := g.Files[path]
	if !ok || ref != g.DefaultBranch {
		return nil, notFound(path)
	}
	return []byte(text), nil
}

func (g *GitHub) Permission(_ context.Context, login string) (string, error) {
	if role, ok := g.Roles[login]; ok {
		return role, nil
	}
	return "none", nil
}

func (g *GitHub) Issue(_ context.Context, number int) (github.Issue, error) {
	if issue, ok := g.IssuesByNumber[number]; ok {
		return *issue, nil
	}
	return github.Issue{}, notFound(fmt.Sprint(number))
}

func (g *GitHub) PullRequest(_ context.Context, number int) (github.PullRequest, error) {
	for _, pr := range g.PRs {
		if pr.Number == number {
			return *pr, nil
		}
	}
	return github.PullRequest{}, notFound(fmt.Sprint(number))
}

func (g *GitHub) PullRequests(_ context.Context, branch, state string) ([]github.PullRequest, error) {
	var out []github.PullRequest
	for _, pr := range g.PRs {
		if pr.Head.Ref == branch && (state == "all" || pr.State == state) {
			out = append(out, *pr)
		}
	}
	return out, nil
}

func (g *GitHub) Comments(_ context.Context, number int) ([]github.Comment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]github.Comment(nil), g.CommentsOn[number]...), nil
}

func (g *GitHub) RecentComments(_ context.Context, since time.Time) ([]github.Comment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []github.Comment
	for _, comments := range g.CommentsOn {
		for _, comment := range comments {
			if !comment.CreatedAt.Before(since) {
				out = append(out, comment)
			}
		}
	}
	return out, nil
}

func (g *GitHub) Reviews(_ context.Context, number int) ([]github.Review, error) {
	return g.ReviewsOn[number], nil
}

func (g *GitHub) ReviewComments(_ context.Context, number int) ([]github.ReviewComment, error) {
	return g.ReviewCommentsOn[number], nil
}

func (g *GitHub) Issues(_ context.Context, label string) ([]github.Issue, error) {
	var out []github.Issue
	for _, issue := range g.IssuesByNumber {
		if issue.State == "open" && issue.HasLabel(label) {
			out = append(out, *issue)
		}
	}
	return out, nil
}

func (g *GitHub) CreateComment(_ context.Context, number int, body string) (github.Comment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	comment := github.Comment{ID: g.id(), Body: body, User: g.Bot, CreatedAt: g.Now}
	g.CommentsOn[number] = append(g.CommentsOn[number], comment)
	return comment, nil
}

func (g *GitHub) UpdateComment(_ context.Context, id int64, body string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for number, comments := range g.CommentsOn {
		for index := range comments {
			if comments[index].ID == id {
				g.CommentsOn[number][index].Body = body
				return nil
			}
		}
	}
	return notFound(fmt.Sprint(id))
}

func (g *GitHub) React(_ context.Context, kind string, id int64, content string) error {
	g.Reactions = append(g.Reactions, fmt.Sprintf("%s:%d:%s", kind, id, content))
	return nil
}

func (g *GitHub) ReactIssue(_ context.Context, number int, content string) error {
	g.Reactions = append(g.Reactions, fmt.Sprintf("issue#%d:%s", number, content))
	return nil
}

func (g *GitHub) CreateIssue(_ context.Context, title, body string, labels []string) (github.Issue, error) {
	number := 100 + len(g.IssuesByNumber) + len(g.PRs)
	issue := &github.Issue{Number: number, Title: title, Body: body, State: "open", User: g.Bot, HTMLURL: fmt.Sprintf("https://github.test/issues/%d", number)}
	for _, label := range labels {
		issue.Labels = append(issue.Labels, github.Label{Name: label})
	}
	g.IssuesByNumber[number] = issue
	return *issue, nil
}

func (g *GitHub) UpdateIssue(_ context.Context, number int, title, body string) error {
	if issue, ok := g.IssuesByNumber[number]; ok {
		issue.Title, issue.Body = title, body
		return nil
	}
	for _, pr := range g.PRs {
		if pr.Number == number {
			pr.Title, pr.Body = title, body
			return nil
		}
	}
	return notFound(fmt.Sprint(number))
}

func (g *GitHub) AddLabels(_ context.Context, number int, labels []string) error {
	for _, pr := range g.PRs {
		if pr.Number == number {
			for _, label := range labels {
				pr.Labels = append(pr.Labels, github.Label{Name: label})
			}
		}
	}
	return nil
}

func (g *GitHub) EnsureLabel(_ context.Context, name, _, _ string) error {
	g.Labels[name] = true
	return nil
}

func (g *GitHub) CreatePullRequest(_ context.Context, title, body, head, base string) (github.PullRequest, error) {
	number := 100 + len(g.IssuesByNumber) + len(g.PRs)
	pr := &github.PullRequest{Number: number, Title: title, Body: body, State: "open", User: g.Bot, HTMLURL: fmt.Sprintf("https://github.test/pull/%d", number)}
	pr.Head.Ref, pr.Base.Ref = head, base
	g.PRs = append(g.PRs, pr)
	return *pr, nil
}

// AddPR adds a pull request from a branch of OWNER/NAME.
func (g *GitHub) AddPR(number int, branch, author, body, state string, repo string) *github.PullRequest {
	pr := &github.PullRequest{Number: number, Title: fmt.Sprintf("PR %d", number), Body: body, State: state, User: github.User{Login: author, Type: kind(author)}}
	pr.Head.Ref, pr.Head.SHA, pr.Base.Ref = branch, "headsha", g.DefaultBranch
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{FullName: repo}
	g.PRs = append(g.PRs, pr)
	return pr
}

func kind(login string) string {
	if strings.HasSuffix(login, "[bot]") {
		return "Bot"
	}
	return "User"
}

// BotComments are the bot's comments on a thread.
func (g *GitHub) BotComments(number int) []string {
	var out []string
	for _, comment := range g.CommentsOn[number] {
		if comment.User.Login == g.Bot.Login {
			out = append(out, comment.Body)
		}
	}
	return out
}
