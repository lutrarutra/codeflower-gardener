// Package github is the small part of GitHub's REST API the gardener uses.
package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DefaultAPI is github.com's API root.
const DefaultAPI = "https://api.github.com"

// Client calls the API for one repository.
type Client struct {
	// Base is the API root, DefaultAPI when empty.
	Base string
	// Repo is OWNER/NAME.
	Repo string
	// Token is a fixed token; Auth, when set, gives one for each request
	// instead (installation tokens expire after an hour).
	Token string
	Auth  func(ctx context.Context) (string, error)
	HTTP  *http.Client
}

// New makes a client for a repository whose requests take their token from
// auth.
func New(base, repo string, auth func(ctx context.Context) (string, error)) *Client {
	return &Client{Base: base, Repo: repo, Auth: auth, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// Error is an API answer that was not a success.
type Error struct {
	Status  int
	Method  string
	Path    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("GitHub %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// IsNotFound reports whether err is a 404.
func IsNotFound(err error) bool {
	var apiError *Error
	return errors.As(err, &apiError) && apiError.Status == http.StatusNotFound
}

// Do sends a request; path is relative to the API root, and "{repo}" in it is
// replaced by the repository. out may be nil.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	_, err := c.do(ctx, method, path, body, out)
	return err
}

// DoPage is Do for lists with cursor pagination: it also returns the path of
// the next page (from the Link header), empty on the last.
func (c *Client) DoPage(ctx context.Context, method, path string, body, out any) (string, error) {
	header, err := c.do(ctx, method, path, body, out)
	if err != nil {
		return "", err
	}
	return nextPage(header.Get("Link"), c.base()), nil
}

var linkPattern = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func nextPage(link, base string) string {
	match := linkPattern.FindStringSubmatch(link)
	if match == nil {
		return ""
	}
	return strings.TrimPrefix(match[1], base)
}

func (c *Client) base() string {
	if c.Base == "" {
		return DefaultAPI
	}
	return strings.TrimSuffix(c.Base, "/")
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	path = strings.ReplaceAll(path, "{repo}", c.Repo)
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base()+path, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "codeflower-gardener")
	token := c.Token
	if c.Auth != nil {
		if token, err = c.Auth(ctx); err != nil {
			return nil, err
		}
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 300 {
		var answer struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &answer)
		if answer.Message == "" {
			answer.Message = strings.TrimSpace(string(data))
		}
		return nil, &Error{Status: response.StatusCode, Method: method, Path: path, Message: answer.Message}
	}
	if out != nil && len(data) > 0 {
		return response.Header, json.Unmarshal(data, out)
	}
	return response.Header, nil
}

// list fetches every page of a list endpoint (per_page=100), up to max items.
func list[T any](ctx context.Context, c *Client, path string, max int) ([]T, error) {
	var all []T
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	for page := 1; ; page++ {
		var items []T
		if err := c.Do(ctx, http.MethodGet, fmt.Sprintf("%s%sper_page=100&page=%d", path, separator, page), nil, &items); err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < 100 || (max > 0 && len(all) >= max) {
			return all, nil
		}
	}
}

// User is an account.
type User struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

// IsBot reports whether the account is a bot (an App or a bot account).
func (u User) IsBot() bool {
	return u.Type == "Bot" || strings.HasSuffix(u.Login, "[bot]")
}

// Label is an issue label.
type Label struct {
	Name string `json:"name"`
}

// Issue is an issue or a pull request seen as one.
type Issue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	User        User      `json:"user"`
	Labels      []Label   `json:"labels"`
	HTMLURL     string    `json:"html_url"`
	CreatedAt   time.Time `json:"created_at"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request,omitempty"`
	AuthorAssociation string `json:"author_association"`
}

// HasLabel reports whether the issue carries a label.
func (i Issue) HasLabel(name string) bool {
	for _, label := range i.Labels {
		if strings.EqualFold(label.Name, name) {
			return true
		}
	}
	return false
}

// Ref is a pull request's head or base.
type Ref struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

// PullRequest is a pull request.
type PullRequest struct {
	Number  int     `json:"number"`
	Title   string  `json:"title"`
	Body    string  `json:"body"`
	State   string  `json:"state"`
	Merged  bool    `json:"merged"`
	User    User    `json:"user"`
	Head    Ref     `json:"head"`
	Base    Ref     `json:"base"`
	Labels  []Label `json:"labels"`
	HTMLURL string  `json:"html_url"`
	// MergedAt is set once merged (in lists, where Merged is absent).
	MergedAt *time.Time `json:"merged_at"`
}

// HasLabel reports whether the pull request carries a label.
func (p PullRequest) HasLabel(name string) bool {
	return Issue{Labels: p.Labels}.HasLabel(name)
}

// Comment is an issue or pull request conversation comment.
type Comment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	HTMLURL   string    `json:"html_url"`
	IssueURL  string    `json:"issue_url"`
}

// Review is a submitted pull request review.
type Review struct {
	ID          int64     `json:"id"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	User        User      `json:"user"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// ReviewComment is a comment on a line of a pull request's diff.
type ReviewComment struct {
	ID                  int64     `json:"id"`
	PullRequestReviewID int64     `json:"pull_request_review_id"`
	Body                string    `json:"body"`
	User                User      `json:"user"`
	Path                string    `json:"path"`
	Line                *int      `json:"line"`
	OriginalLine        *int      `json:"original_line"`
	DiffHunk            string    `json:"diff_hunk"`
	CreatedAt           time.Time `json:"created_at"`
	InReplyToID         int64     `json:"in_reply_to_id"`
}

// Repository is the repository's own record.
type Repository struct {
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	HTMLURL       string `json:"html_url"`
}

// Repository reads the repository.
func (c *Client) Repository(ctx context.Context) (Repository, error) {
	var repo Repository
	err := c.Do(ctx, http.MethodGet, "/repos/{repo}", nil, &repo)
	return repo, err
}

// File reads a file at a ref.
func (c *Client) File(ctx context.Context, path, ref string) ([]byte, error) {
	var file struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Type     string `json:"type"`
	}
	escaped := (&url.URL{Path: path}).EscapedPath()
	if err := c.Do(ctx, http.MethodGet, "/repos/{repo}/contents/"+escaped+"?ref="+url.QueryEscape(ref), nil, &file); err != nil {
		return nil, err
	}
	if file.Type != "file" || file.Encoding != "base64" {
		return nil, fmt.Errorf("%s at %s is not a file", path, ref)
	}
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
}

// Permission is a user's role in the repository: admin, maintain, write,
// triage, read or none.
func (c *Client) Permission(ctx context.Context, login string) (string, error) {
	var answer struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
	}
	err := c.Do(ctx, http.MethodGet, "/repos/{repo}/collaborators/"+url.PathEscape(login)+"/permission", nil, &answer)
	if IsNotFound(err) {
		return "none", nil
	}
	if err != nil {
		return "", err
	}
	// role_name tells triage and maintain apart; permission folds them into
	// read and write.
	switch answer.RoleName {
	case "admin", "maintain", "write", "triage", "read":
		return answer.RoleName, nil
	}
	return answer.Permission, nil
}

// Issue reads an issue (or a pull request as an issue).
func (c *Client) Issue(ctx context.Context, number int) (Issue, error) {
	var issue Issue
	err := c.Do(ctx, http.MethodGet, fmt.Sprintf("/repos/{repo}/issues/%d", number), nil, &issue)
	return issue, err
}

// PullRequest reads a pull request.
func (c *Client) PullRequest(ctx context.Context, number int) (PullRequest, error) {
	var pr PullRequest
	err := c.Do(ctx, http.MethodGet, fmt.Sprintf("/repos/{repo}/pulls/%d", number), nil, &pr)
	return pr, err
}

// PullRequests lists pull requests from a branch of this repository; state is
// open, closed or all.
func (c *Client) PullRequests(ctx context.Context, branch, state string) ([]PullRequest, error) {
	owner, _, _ := strings.Cut(c.Repo, "/")
	path := fmt.Sprintf("/repos/{repo}/pulls?state=%s&head=%s", state, url.QueryEscape(owner+":"+branch))
	return list[PullRequest](ctx, c, path, 300)
}

// Comments lists an issue's or pull request's conversation comments.
func (c *Client) Comments(ctx context.Context, number int) ([]Comment, error) {
	return list[Comment](ctx, c, fmt.Sprintf("/repos/{repo}/issues/%d/comments", number), 0)
}

// RecentComments lists the repository's issue and pull request comments since
// a time.
func (c *Client) RecentComments(ctx context.Context, since time.Time) ([]Comment, error) {
	path := "/repos/{repo}/issues/comments?sort=created&direction=asc&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	return list[Comment](ctx, c, path, 3000)
}

// Reviews lists a pull request's reviews.
func (c *Client) Reviews(ctx context.Context, number int) ([]Review, error) {
	return list[Review](ctx, c, fmt.Sprintf("/repos/{repo}/pulls/%d/reviews", number), 0)
}

// ReviewComments lists a pull request's diff comments.
func (c *Client) ReviewComments(ctx context.Context, number int) ([]ReviewComment, error) {
	return list[ReviewComment](ctx, c, fmt.Sprintf("/repos/{repo}/pulls/%d/comments", number), 0)
}

// Issues lists open issues with a label.
func (c *Client) Issues(ctx context.Context, label string) ([]Issue, error) {
	return list[Issue](ctx, c, "/repos/{repo}/issues?state=open&labels="+url.QueryEscape(label), 500)
}

// CreateComment writes a comment on an issue or pull request.
func (c *Client) CreateComment(ctx context.Context, number int, body string) (Comment, error) {
	var comment Comment
	err := c.Do(ctx, http.MethodPost, fmt.Sprintf("/repos/{repo}/issues/%d/comments", number), map[string]string{"body": body}, &comment)
	return comment, err
}

// UpdateComment replaces a comment's text.
func (c *Client) UpdateComment(ctx context.Context, id int64, body string) error {
	return c.Do(ctx, http.MethodPatch, fmt.Sprintf("/repos/{repo}/issues/comments/%d", id), map[string]string{"body": body}, nil)
}

// React adds a reaction (e.g. eyes) to a comment; kind is issue for
// conversation comments, review for diff comments.
func (c *Client) React(ctx context.Context, kind string, id int64, content string) error {
	path := fmt.Sprintf("/repos/{repo}/issues/comments/%d/reactions", id)
	if kind == "review" {
		path = fmt.Sprintf("/repos/{repo}/pulls/comments/%d/reactions", id)
	}
	return c.Do(ctx, http.MethodPost, path, map[string]string{"content": content}, nil)
}

// ReactIssue adds a reaction to an issue's or pull request's description.
func (c *Client) ReactIssue(ctx context.Context, number int, content string) error {
	return c.Do(ctx, http.MethodPost, fmt.Sprintf("/repos/{repo}/issues/%d/reactions", number), map[string]string{"content": content}, nil)
}

// CreateIssue opens an issue.
func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string) (Issue, error) {
	var issue Issue
	err := c.Do(ctx, http.MethodPost, "/repos/{repo}/issues", map[string]any{"title": title, "body": body, "labels": labels}, &issue)
	return issue, err
}

// UpdateIssue changes an issue's or pull request's title and body.
func (c *Client) UpdateIssue(ctx context.Context, number int, title, body string) error {
	return c.Do(ctx, http.MethodPatch, fmt.Sprintf("/repos/{repo}/issues/%d", number), map[string]string{"title": title, "body": body}, nil)
}

// AddLabels adds labels to an issue or pull request.
func (c *Client) AddLabels(ctx context.Context, number int, labels []string) error {
	return c.Do(ctx, http.MethodPost, fmt.Sprintf("/repos/{repo}/issues/%d/labels", number), map[string]any{"labels": labels}, nil)
}

// EnsureLabel creates a label unless it exists.
func (c *Client) EnsureLabel(ctx context.Context, name, color, description string) error {
	err := c.Do(ctx, http.MethodPost, "/repos/{repo}/labels", map[string]string{"name": name, "color": color, "description": description}, nil)
	var apiError *Error
	if errors.As(err, &apiError) && apiError.Status == http.StatusUnprocessableEntity {
		return nil // already there
	}
	return err
}

// CreatePullRequest opens a pull request.
func (c *Client) CreatePullRequest(ctx context.Context, title, body, head, base string) (PullRequest, error) {
	var pr PullRequest
	err := c.Do(ctx, http.MethodPost, "/repos/{repo}/pulls", map[string]any{"title": title, "body": body, "head": head, "base": base, "maintainer_can_modify": true}, &pr)
	return pr, err
}

// User reads an account by login.
func (c *Client) User(ctx context.Context, login string) (User, error) {
	var user User
	err := c.Do(ctx, http.MethodGet, "/users/"+url.PathEscape(login), nil, &user)
	return user, err
}
