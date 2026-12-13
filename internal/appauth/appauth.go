// Package appauth signs in as the gardener's GitHub App: the App's own token
// (a JWT signed with its private key) for the App's endpoints, and an
// installation token per repository, limited to that repository, for
// everything else. Installation tokens last an hour; they are kept and
// renewed five minutes before they expire.
package appauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
)

// JWT is a token that authenticates as the App itself, for ten minutes.
func JWT(appID int64, privateKey []byte, now time.Time) (string, error) {
	key, err := parseKey(privateKey)
	if err != nil {
		return "", err
	}
	encode := func(value any) string {
		data, _ := json.Marshal(value)
		return base64.RawURLEncoding.EncodeToString(data)
	}
	unsigned := encode(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." +
		encode(map[string]int64{"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": appID})
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func parseKey(privateKey []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(privateKey)
	if block == nil {
		return nil, errors.New("the App's key is not a PEM file")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("reading the App's key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the App's key is not an RSA key")
	}
	return key, nil
}

// App is the gardener's GitHub App.
type App struct {
	ID  int64
	Key []byte
	// API is GitHub's API root (github.DefaultAPI when empty).
	API  string
	HTTP *http.Client
	Now  func() time.Time

	mu     sync.Mutex
	tokens map[string]token
}

type token struct {
	value   string
	expires time.Time
}

// renewBefore is how long before it expires a token is replaced.
const renewBefore = 5 * time.Minute

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Client is a client that authenticates as the App (for /app endpoints).
func (a *App) Client() *github.Client {
	return &github.Client{Base: a.API, HTTP: a.HTTP, Auth: func(context.Context) (string, error) {
		return JWT(a.ID, a.Key, a.now())
	}}
}

// Repo is a client for a repository that authenticates with an installation
// token limited to it.
func (a *App) Repo(repo string) *github.Client {
	client := github.New(a.API, repo, func(ctx context.Context) (string, error) { return a.Token(ctx, repo) })
	if a.HTTP != nil {
		client.HTTP = a.HTTP
	}
	return client
}

// Token is an installation token for one repository, with the App's
// permissions on it and on nothing else.
func (a *App) Token(ctx context.Context, repo string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cached, ok := a.tokens[repo]; ok && a.now().Before(cached.expires.Add(-renewBefore)) {
		return cached.value, nil
	}
	app := a.Client()
	app.Repo = repo
	var installation struct {
		ID int64 `json:"id"`
	}
	if err := app.Do(ctx, http.MethodGet, "/repos/{repo}/installation", nil, &installation); err != nil {
		if github.IsNotFound(err) {
			return "", fmt.Errorf("the gardener's App is not installed on %s", repo)
		}
		return "", err
	}
	_, name, _ := strings.Cut(repo, "/")
	var answer struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installation.ID)
	if err := app.Do(ctx, http.MethodPost, path, map[string]any{"repositories": []string{name}}, &answer); err != nil {
		return "", fmt.Errorf("an installation token for %s: %w", repo, err)
	}
	if a.tokens == nil {
		a.tokens = map[string]token{}
	}
	a.tokens[repo] = token{value: answer.Token, expires: answer.ExpiresAt}
	return answer.Token, nil
}

// Installation reports whether the App is installed on the repository, and
// the permissions the installation grants.
func (a *App) Installation(ctx context.Context, repo string) (bool, map[string]string, error) {
	app := a.Client()
	app.Repo = repo
	var installation struct {
		Permissions map[string]string `json:"permissions"`
	}
	err := app.Do(ctx, http.MethodGet, "/repos/{repo}/installation", nil, &installation)
	if github.IsNotFound(err) {
		return false, nil, nil
	}
	return err == nil, installation.Permissions, err
}

// Identity is the App as GitHub shows it.
type Identity struct {
	ID       int64  `json:"id"`
	ClientID string `json:"client_id"`
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	HTMLURL  string `json:"html_url"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// Bot is the login the App's comments and commits appear under.
func (i Identity) Bot() string { return i.Slug + "[bot]" }

// Describe reads the App's slug, name and page.
func (a *App) Describe(ctx context.Context) (Identity, error) {
	var identity Identity
	if err := a.Client().Do(ctx, http.MethodGet, "/app", nil, &identity); err != nil {
		return identity, fmt.Errorf("reading App %d with its key: %w", a.ID, err)
	}
	return identity, nil
}

// HookConfig is the App's webhook.
type HookConfig struct {
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	// Secret is "********" when one is set.
	Secret      string `json:"secret,omitempty"`
	InsecureSSL string `json:"insecure_ssl,omitempty"`
}

// Hook reads the App's webhook configuration.
func (a *App) Hook(ctx context.Context) (HookConfig, error) {
	var hook HookConfig
	err := a.Client().Do(ctx, http.MethodGet, "/app/hook/config", nil, &hook)
	return hook, err
}

// SetHookURL points the App's webhook at url, sending JSON.
func (a *App) SetHookURL(ctx context.Context, url string) error {
	return a.Client().Do(ctx, http.MethodPatch, "/app/hook/config", map[string]string{"url": url, "content_type": "json"}, nil)
}

// Delivery is one webhook delivery as the App's delivery log lists it.
type Delivery struct {
	ID          int64     `json:"id"`
	GUID        string    `json:"guid"`
	DeliveredAt time.Time `json:"delivered_at"`
	Redelivery  bool      `json:"redelivery"`
	Status      string    `json:"status"`
	StatusCode  int       `json:"status_code"`
	Event       string    `json:"event"`
	Action      string    `json:"action"`
}

// OK reports whether the gardener took the delivery.
func (d Delivery) OK() bool { return d.StatusCode >= 200 && d.StatusCode < 300 }

// Deliveries lists the App's webhook deliveries newer than since, newest
// first (at most 1000).
func (a *App) Deliveries(ctx context.Context, since time.Time) ([]Delivery, error) {
	client := a.Client()
	var all []Delivery
	path := "/app/hook/deliveries?per_page=100"
	for path != "" && len(all) < 1000 {
		var page []Delivery
		next, err := client.DoPage(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return all, err
		}
		for _, delivery := range page {
			if !delivery.DeliveredAt.After(since) {
				return all, nil
			}
			all = append(all, delivery)
		}
		path = next
	}
	return all, nil
}

// Redeliver asks GitHub to send a delivery again.
func (a *App) Redeliver(ctx context.Context, id int64) error {
	return a.Client().Do(ctx, http.MethodPost, fmt.Sprintf("/app/hook/deliveries/%d/attempts", id), nil, nil)
}
