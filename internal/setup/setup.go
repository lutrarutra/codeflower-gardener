// Package setup is what `codeflower-gardener init` needs: creating the GitHub
// App through GitHub's manifest flow, checking that it is installed, and the
// files a repository gets.
package setup

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
)

//go:embed templates/*
var files embed.FS

var templates = template.Must(template.New("").ParseFS(files, "templates/*"))

// FileData fills the repository's files.
type FileData struct {
	Agent, Trigger, Label string
	// Minute is the workflow's minute past each hour.
	Minute int
	// Major is the gardener's major version tag the workflow calls (v0).
	Major string
}

// Files are the repository's new files, by path.
func Files(data FileData) (map[string]string, error) {
	out := map[string]string{}
	for path, name := range map[string]string{
		".github/codeflower-gardener.yml": "config.yml",
		".github/workflows/gardener.yml":  "workflow.yml",
	} {
		var b bytes.Buffer
		if err := templates.ExecuteTemplate(&b, name, data); err != nil {
			return nil, err
		}
		out[path] = b.String()
	}
	return out, nil
}

// App is a GitHub App the gardener acts as.
type App struct {
	ID int64 `json:"id"`
	// ClientID is what the workflow signs in with (GARDENER_CLIENT_ID).
	ClientID string `json:"client_id"`
	Slug     string `json:"slug"`
	HTMLURL  string `json:"html_url"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
	// PEM is the private key.
	PEM string `json:"pem"`
}

// Manifest is the App's manifest: the permissions the gardener needs and no
// more (no workflows permission, no webhook, no events).
func Manifest(name, redirect string) map[string]any {
	return map[string]any{
		"name":         name,
		"url":          "https://github.com/lutrarutra/codeflower-gardener",
		"description":  "Runs coding agents on this repository from GitHub Actions (codeflower-gardener).",
		"redirect_url": redirect,
		"public":       false,
		"hook_attributes": map[string]any{
			"url":    "https://github.com/lutrarutra/codeflower-gardener",
			"active": false,
		},
		"default_permissions": map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"issues":        "write",
			"metadata":      "read",
		},
		"default_events": []string{},
	}
}

// CreateApp runs GitHub's App manifest flow: it serves a page on 127.0.0.1
// that posts the manifest to GitHub, waits for GitHub to send the browser
// back with a code, and trades the code for the App and its private key.
// org creates the App for an organization; open shows a URL to the user.
func CreateApp(ctx context.Context, name, org, apiBase, webBase string, open func(url string)) (App, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return App{}, err
	}
	defer listener.Close()
	base := "http://" + listener.Addr().String()
	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return App{}, err
	}
	state := hex.EncodeToString(stateBytes)
	manifest, _ := json.Marshal(Manifest(name, base+"/callback"))
	target := webBase + "/settings/apps/new?state=" + state
	if org != "" {
		target = fmt.Sprintf("%s/organizations/%s/settings/apps/new?state=%s", webBase, org, state)
	}

	result := make(chan App, 1)
	failure := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!DOCTYPE html><meta charset="utf-8"><title>codeflower-gardener</title>
<body onload="document.forms[0].submit()" style="font-family:system-ui;margin:3em">
<p>Taking you to GitHub to create the gardener's App…</p>
<form method="post" action="%s"><input type="hidden" name="manifest" value="%s">
<button type="submit">Continue to GitHub</button></form>`, html.EscapeString(target), html.EscapeString(string(manifest)))
	})
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != state {
			http.Error(w, "unexpected state", http.StatusBadRequest)
			return
		}
		app, err := convert(r.Context(), apiBase, r.URL.Query().Get("code"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			failure <- err
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		install := app.HTMLURL + "/installations/new"
		fmt.Fprintf(w, `<!DOCTYPE html><meta charset="utf-8"><title>codeflower-gardener</title>
<body style="font-family:system-ui;margin:3em"><h1>Created %s</h1>
<p>Now <a href="%s">install it on your repository</a>, then go back to the terminal.</p>`, html.EscapeString(app.Slug), html.EscapeString(install))
		result <- app
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go server.Serve(listener)
	defer server.Close()
	open(base + "/")

	select {
	case app := <-result:
		return app, nil
	case err := <-failure:
		return App{}, err
	case <-ctx.Done():
		return App{}, ctx.Err()
	case <-time.After(30 * time.Minute):
		return App{}, errors.New("no App was created within 30 minutes")
	}
}

func convert(ctx context.Context, apiBase, code string) (App, error) {
	if code == "" {
		return App{}, errors.New("GitHub sent no code")
	}
	client := &github.Client{Base: apiBase}
	var app App
	err := client.Do(ctx, http.MethodPost, "/app-manifests/"+code+"/conversions", nil, &app)
	if err == nil && (app.ID == 0 || app.PEM == "") {
		err = errors.New("GitHub's answer has no App id or key")
	}
	return app, err
}

// JWT is a token that authenticates as the App itself, for ten minutes.
func JWT(appID int64, privateKey []byte, now time.Time) (string, error) {
	block, _ := pem.Decode(privateKey)
	if block == nil {
		return "", errors.New("the App's key is not a PEM file")
	}
	var key *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = parsed
	} else if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("the App's key is not an RSA key")
		}
		key = rsaKey
	} else {
		return "", fmt.Errorf("reading the App's key: %w", err)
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

// Installation reports whether the App is installed on the repository, and
// the permissions the installation grants.
func Installation(ctx context.Context, apiBase, repo string, appID int64, privateKey []byte) (bool, map[string]string, error) {
	token, err := JWT(appID, privateKey, time.Now())
	if err != nil {
		return false, nil, err
	}
	client := &github.Client{Base: apiBase, Repo: repo, Token: token}
	var installation struct {
		Permissions map[string]string `json:"permissions"`
	}
	err = client.Do(ctx, http.MethodGet, "/repos/{repo}/installation", nil, &installation)
	if github.IsNotFound(err) {
		return false, nil, nil
	}
	return err == nil, installation.Permissions, err
}

// MissingPermissions are the gardener's permissions an installation lacks.
func MissingPermissions(granted map[string]string) []string {
	var missing []string
	for _, name := range []string{"contents", "pull_requests", "issues"} {
		if granted[name] != "write" {
			missing = append(missing, name+": write")
		}
	}
	return missing
}

// SaveApp keeps the App's id, slug and key in the user's config folder, so
// init in another repository can reuse it.
func SaveApp(app App) (string, error) {
	directory, err := AppsDirectory()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(directory, app.Slug+".json")
	data, _ := json.MarshalIndent(app, "", "  ")
	return path, os.WriteFile(path, data, 0o600)
}

// SavedApps are the Apps init created before.
func SavedApps() ([]App, error) {
	directory, err := AppsDirectory()
	if err != nil {
		return nil, err
	}
	paths, _ := filepath.Glob(filepath.Join(directory, "*.json"))
	var apps []App
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var app App
		if json.Unmarshal(data, &app) == nil && app.ID != 0 && app.PEM != "" {
			apps = append(apps, app)
		}
	}
	return apps, nil
}

// AppsDirectory is where SaveApp keeps Apps.
func AppsDirectory() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "codeflower-gardener", "apps"), nil
}

// DefaultAppName is a name for a new App: GitHub App names are unique, so it
// carries the owner's login (at most 34 characters).
func DefaultAppName(owner string) string {
	name := owner + "-gardener"
	if len(name) > 34 {
		name = strings.TrimRight(owner[:34-len("-gardener")], "-") + "-gardener"
	}
	return name
}

// Describe reads an App's slug, page and owner with its own token.
func Describe(ctx context.Context, apiBase string, appID int64, privateKey []byte) (App, error) {
	token, err := JWT(appID, privateKey, time.Now())
	if err != nil {
		return App{}, err
	}
	client := &github.Client{Base: apiBase, Token: token}
	var app App
	if err := client.Do(ctx, http.MethodGet, "/app", nil, &app); err != nil {
		return App{}, fmt.Errorf("reading App %d with its key: %w", appID, err)
	}
	app.PEM = string(privateKey)
	return app, nil
}
