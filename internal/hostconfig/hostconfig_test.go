package hostconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sample = `
listen: 127.0.0.1:9000
public_url: https://gardener.example.org
app: {id: 123, client_id: Iv1.abc, key: apps/123.pem, webhook_secret: apps/123.secret}
engine: podman
parallel: 3
state: ~/gardener-state
codeflower: bin/codeflower
repos: [Owner/Repo, owner/other]
`

func TestParseAndPaths(t *testing.T) {
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	c.SetPath(filepath.Join(directory, "serve.yml"))
	home, _ := os.UserHomeDir()
	switch {
	case c.ListenAddress() != "127.0.0.1:9000", c.EngineName() != "podman", c.Workers() != 3:
		t.Fatalf("%+v", c)
	case c.KeyFile() != filepath.Join(directory, "apps", "123.pem"), c.SecretFile() != filepath.Join(directory, "apps", "123.secret"):
		t.Fatalf("key %s, secret %s", c.KeyFile(), c.SecretFile())
	case c.SecretsFile() != filepath.Join(directory, SecretsName):
		t.Fatalf("secrets %s", c.SecretsFile())
	case c.StateDirectory() != filepath.Join(home, "gardener-state"):
		t.Fatalf("state %s", c.StateDirectory())
	case c.CodeflowerCommand() != filepath.Join(directory, "bin", "codeflower"):
		t.Fatalf("codeflower %s", c.CodeflowerCommand())
	}
	if !c.Serves("owner/repo") || c.Canonical("OWNER/REPO") != "Owner/Repo" || c.Serves("owner/third") {
		t.Fatal("repos")
	}
	if c.AddRepo("OWNER/repo") || !c.AddRepo("owner/third") || len(c.Repos) != 3 {
		t.Fatalf("AddRepo: %v", c.Repos)
	}
	if ProjectName("Owner/My.Repo") != "gardener-owner-my.repo" {
		t.Fatal(ProjectName("Owner/My.Repo"))
	}
	defaults := &Config{}
	if defaults.ListenAddress() != DefaultListen || defaults.EngineName() != "docker" || defaults.CodeflowerCommand() != "codeflower" || defaults.Workers() != DefaultParallel {
		t.Fatalf("defaults %+v", defaults)
	}
}

func TestValidate(t *testing.T) {
	for text, want := range map[string]string{
		"app: {id: 1, key: k, webhook_secret: s}\nrepos: [a/b]\nport: 1\n": "port",
		"repos: [a/b]\n": "app.id",
		"app: {id: 1, key: k, webhook_secret: s}\npublic_url: http://x\n":                    "https",
		"app: {id: 1, key: k, webhook_secret: s}\npublic_url: https://….trycloudflare.com\n": "not a host name",
		"app: {id: 1, key: k, webhook_secret: s}\npublic_url: https://x.org/webhook\n":       "without a path",
		"app: {id: 1, key: k, webhook_secret: s}\nengine: slurm\n":                           "docker or podman",
		"app: {id: 1, key: k, webhook_secret: s}\nrepos: [a/b, A/B]\n":                       "twice",
		"app: {id: 1, key: k, webhook_secret: s}\nrepos: [nope]\n":                           "OWNER/NAME",
		"app: {id: 1, key: k, webhook_secret: s}\nlisten: 8787\n":                            "HOST:PORT",
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
}

func TestSaveAndLoad(t *testing.T) {
	c, _ := Parse([]byte(sample))
	path := filepath.Join(t.TempDir(), "config", "serve.yml")
	c.SetPath(path)
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	loaded, err := Load(path)
	if err != nil || loaded.App.ID != 123 || len(loaded.Repos) != 2 || loaded.Path() != path {
		t.Fatalf("%v %+v", err, loaded)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yml")); err == nil || !strings.Contains(err.Error(), "init") {
		t.Fatalf("missing: %v", err)
	}
}

func TestSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.env")
	if secrets, err := ReadSecrets(path); err != nil || len(secrets) != 0 {
		t.Fatalf("a missing file is no secrets: %v", err)
	}
	if err := SetSecret(path, "ANTHROPIC_API_KEY", "a"); err != nil {
		t.Fatal(err)
	}
	if err := SetSecret(path, "OPENAI_API_KEY", "'o p'"); err != nil {
		t.Fatal(err)
	}
	if err := SetSecret(path, "ANTHROPIC_API_KEY", "b"); err != nil {
		t.Fatal(err)
	}
	secrets, err := ReadSecrets(path)
	if err != nil || secrets["ANTHROPIC_API_KEY"] != "b" || secrets["OPENAI_API_KEY"] != "o p" || len(secrets) != 2 {
		t.Fatalf("%v %v", err, secrets)
	}
	os.Chmod(path, 0o644)
	if _, err := ReadSecrets(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("readable by others: %v", err)
	}
	os.WriteFile(path, []byte("not a line\n"), 0o600)
	if _, err := ReadSecrets(path); err == nil {
		t.Fatal("a bad line")
	}
	secret := filepath.Join(t.TempDir(), "s")
	WriteFile(secret, []byte("  value\n"))
	if value, err := ReadSecret(secret); err != nil || value != "value" {
		t.Fatalf("%q %v", value, err)
	}
	WriteFile(secret, []byte("\n"))
	if _, err := ReadSecret(secret); err == nil {
		t.Fatal("an empty secret")
	}
}

func TestCheckPublicURL(t *testing.T) {
	for _, good := range []string{"https://gardener.example.org", "https://electron-regularly-amenities-auto.trycloudflare.com/", "https://10.0.0.1:8443", "https://[::1]"} {
		if err := CheckPublicURL(good); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	for _, bad := range []string{"http://x.org", "https://", "https://….trycloudflare.com", "https://-x.org", "https://x.org/hook", "https://x.org?a=1", "https://u:p@x.org"} {
		if err := CheckPublicURL(bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

func TestAgentEndpoints(t *testing.T) {
	c, err := Parse([]byte(sample + "agents:\n  opencode: {provider: openrouter}\n  dsh: {base_url: http://llm.cluster:8000/v1, models: [qwen3-coder]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Agents["opencode"].Provider != "openrouter" || c.Agents["dsh"].Models[0] != "qwen3-coder" {
		t.Fatalf("%+v", c.Agents)
	}
	for _, entry := range []string{"copilot: {provider: openrouter}", "copilot: {provider: openrouter, models: [openrouter/free]}", "copilot: {provider: deepseek, base_url: https://api.deepseek.com/v1}",
		"pi: {provider: google}", "pi: {base_url: http://llm.cluster:8000/v1, models: [qwen3-coder]}"} {
		if _, err := Parse([]byte(sample + "agents:\n  " + entry + "\n")); err != nil {
			t.Errorf("%s: %v", entry, err)
		}
	}
	for entry, want := range map[string]string{
		"claude: {provider: anthropic}":        "only dsh, opencode, copilot and pi",
		"dsh: {provider: deepseek}":            "dsh has one provider",
		"dsh: {base_url: llm.cluster/v1}":      "not an http(s) URL",
		"opencode: {}":                         "give provider or base_url",
		"opencode: {provider: x, models: [a]}": "only with base_url",
		"copilot: {provider: deepseek}":        "Copilot knows openai, anthropic, openrouter",
		"pi: {provider: mistral}":              "Pi knows openrouter, anthropic, openai, deepseek, google",
		"pi: {provider: google, models: [a]}":  "only with base_url",
	} {
		if _, err := Parse([]byte(sample + "agents:\n  " + entry + "\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", entry, err, want)
		}
	}
}
