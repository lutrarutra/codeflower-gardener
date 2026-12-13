// Package setup is what `codeflower-gardener init` needs: creating the GitHub
// App through GitHub's manifest flow, keeping its key and webhook secret,
// and the file a repository gets.
package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/github"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
)

//go:embed templates/*
var files embed.FS

var templates = template.Must(template.New("").ParseFS(files, "templates/*"))

// FileData fills the repository's files.
type FileData struct {
	Agent, Trigger, Label string
}

// Files are the repository's new files, by path.
func Files(data FileData) (map[string]string, error) {
	out := map[string]string{}
	for path, name := range map[string]string{
		".github/codeflower-gardener.yml": "config.yml",
	} {
		var b bytes.Buffer
		if err := templates.ExecuteTemplate(&b, name, data); err != nil {
			return nil, err
		}
		out[path] = b.String()
	}
	return out, nil
}

// App is the App GitHub's manifest flow creates.
type App struct {
	ID       int64  `json:"id"`
	ClientID string `json:"client_id"`
	Slug     string `json:"slug"`
	HTMLURL  string `json:"html_url"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
	// PEM is the private key, WebhookSecret the secret GitHub signs the
	// webhook's deliveries with.
	PEM           string `json:"pem"`
	WebhookSecret string `json:"webhook_secret"`
}

// Events are the webhook events the gardener acts on.
var Events = []string{"issues", "issue_comment", "pull_request_review"}

// Manifest is the App's manifest: the permissions the gardener needs and no
// more (no workflows permission), and the webhook at hookURL with the events
// it acts on.
func Manifest(name, redirect, hookURL string) map[string]any {
	return map[string]any{
		"name":         name,
		"url":          "https://github.com/lutrarutra/codeflower-gardener",
		"description":  "Runs coding agents on this repository's issues, pull requests and schedules (codeflower-gardener, self-hosted).",
		"redirect_url": redirect,
		"public":       false,
		"hook_attributes": map[string]any{
			"url":    hookURL,
			"active": true,
		},
		"default_permissions": map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"issues":        "write",
			"metadata":      "read",
		},
		"default_events": Events,
	}
}

// CreateApp runs GitHub's App manifest flow: it serves a page on 127.0.0.1
// that posts the manifest to GitHub, waits for GitHub to send the browser
// back with a code, and trades the code for the App, its private key and its
// webhook secret. org creates the App for an organization; open shows a URL
// to the user.
func CreateApp(ctx context.Context, name, org, hookURL, apiBase, webBase string, open func(url string)) (App, error) {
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
	manifest, _ := json.Marshal(Manifest(name, base+"/callback", hookURL))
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
	if err == nil && (app.ID == 0 || app.PEM == "" || app.WebhookSecret == "") {
		err = errors.New("GitHub's answer has no App id, key or webhook secret")
	}
	return app, err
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

// SaveApp writes the App's key and webhook secret (0600) to the gardener's
// config folder and returns the host config's app section, whose paths are
// relative to that folder.
func SaveApp(app App, directory string) (hostconfig.App, error) {
	key := filepath.Join("apps", fmt.Sprintf("%d.pem", app.ID))
	secret := filepath.Join("apps", fmt.Sprintf("%d.secret", app.ID))
	if err := hostconfig.WriteFile(filepath.Join(directory, key), []byte(app.PEM)); err != nil {
		return hostconfig.App{}, err
	}
	if err := hostconfig.WriteFile(filepath.Join(directory, secret), []byte(app.WebhookSecret+"\n")); err != nil {
		return hostconfig.App{}, err
	}
	return hostconfig.App{ID: app.ID, ClientID: app.ClientID, Key: key, WebhookSecret: secret}, nil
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
