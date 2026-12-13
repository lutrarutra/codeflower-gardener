package setup

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
)

func TestFiles(t *testing.T) {
	files, err := Files(FileData{Agent: "codex", Trigger: "@codeflower-gardener", Label: "gardener"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(files[config.Path]))
	if err != nil {
		t.Fatalf("the starter config must be valid: %v\n%s", err, files[config.Path])
	}
	if cfg.IssueSettings().Agent != "codex" || !cfg.IssuesEnabled() || !cfg.RepliesEnabled() || len(cfg.Tasks) != 0 {
		t.Fatalf("starter config %+v", cfg)
	}
	if len(files) != 1 {
		t.Fatalf("a repository gets only its config now, not %v", files)
	}
	if strings.Contains(files[config.Path], "workflow") {
		t.Errorf("the starter config still talks of a workflow:\n%s", files[config.Path])
	}
}

func TestManifest(t *testing.T) {
	manifest := Manifest("x", "http://127.0.0.1/callback", "https://gardener.example.org/webhook")
	permissions := manifest["default_permissions"].(map[string]string)
	if _, ok := permissions["workflows"]; ok || permissions["contents"] != "write" || len(permissions) != 4 {
		t.Fatalf("permissions %v", permissions)
	}
	hook := manifest["hook_attributes"].(map[string]any)
	if hook["url"] != "https://gardener.example.org/webhook" || hook["active"] != true {
		t.Fatalf("hook %v", hook)
	}
	events := manifest["default_events"].([]string)
	for _, want := range []string{"issues", "issue_comment", "pull_request_review"} {
		if !slices.Contains(events, want) {
			t.Errorf("events lack %s: %v", want, events)
		}
	}
}

func TestSaveApp(t *testing.T) {
	directory := t.TempDir()
	app, err := SaveApp(App{ID: 7, ClientID: "Iv1.x", PEM: "KEY", WebhookSecret: "s3cret"}, directory)
	if err != nil {
		t.Fatal(err)
	}
	if app.ID != 7 || app.ClientID != "Iv1.x" || app.Key != filepath.Join("apps", "7.pem") || app.WebhookSecret != filepath.Join("apps", "7.secret") {
		t.Fatalf("app %+v", app)
	}
	for _, name := range []string{app.Key, app.WebhookSecret} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, info, err)
		}
	}
}

func TestDefaultAppName(t *testing.T) {
	if got := DefaultAppName("lutrarutra"); got != "lutrarutra-gardener" {
		t.Fatal(got)
	}
	if got := DefaultAppName(strings.Repeat("a", 40)); len(got) > 34 || !strings.HasSuffix(got, "-gardener") {
		t.Fatal(got)
	}
}
