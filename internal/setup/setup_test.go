package setup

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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
)

func TestFiles(t *testing.T) {
	files, err := Files(FileData{Agent: "codex", Trigger: "@codeflower-gardener", Label: "gardener", Minute: 17, Major: "v0"})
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
	workflow := files[".github/workflows/gardener.yml"]
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("workflow YAML: %v\n%s", err, workflow)
	}
	for _, want := range []string{`cron: "17 * * * *"`, "gardener.yml@v0", "task: ${{ inputs.task }}", "secrets: inherit",
		"contains(github.event.comment.body, '@codeflower-gardener')", "github.event.label.name == 'gardener'"} {
		if !strings.Contains(workflow, want) {
			t.Errorf("workflow lacks %q:\n%s", want, workflow)
		}
	}
}

func TestJWT(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	now := time.Unix(1_800_000_000, 0)
	token, err := JWT(1234, block, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]int64
	json.Unmarshal(payload, &claims)
	if claims["iss"] != 1234 || claims["iat"] != now.Unix()-60 || claims["exp"] != now.Unix()+540 {
		t.Fatalf("claims %v", claims)
	}
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatalf("signature: %v", err)
	}
	if _, err := JWT(1, []byte("not a key"), now); err == nil {
		t.Fatal("a bad key must fail")
	}
}

func TestInstallation(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/repos/o/installed/installation":
			w.Write([]byte(`{"permissions":{"contents":"write","pull_requests":"write","issues":"read"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	installed, granted, err := Installation(context.Background(), server.URL, "o/installed", 1, block)
	if err != nil || !installed {
		t.Fatalf("installed %v %v", installed, err)
	}
	if missing := MissingPermissions(granted); len(missing) != 1 || missing[0] != "issues: write" {
		t.Fatalf("missing %v", missing)
	}
	installed, _, err = Installation(context.Background(), server.URL, "o/other", 1, block)
	if err != nil || installed {
		t.Fatalf("not installed: %v %v", installed, err)
	}
}

func TestManifestHasNoWorkflowsPermission(t *testing.T) {
	permissions := Manifest("x", "http://127.0.0.1/callback")["default_permissions"].(map[string]string)
	if _, ok := permissions["workflows"]; ok || permissions["contents"] != "write" || len(permissions) != 4 {
		t.Fatalf("permissions %v", permissions)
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
