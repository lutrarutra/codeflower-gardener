package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const newBinary = "new binary"

func testUpdater(t *testing.T, current string, sums func(binary []byte) string) (*updater, string, *strings.Builder) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v0.2.0", http.StatusFound)
		case "/download/v0.2.0/codeflower-gardener-v0.2.0-linux-amd64":
			fmt.Fprint(w, newBinary)
		case "/download/v0.2.0/SHA256SUMS":
			fmt.Fprint(w, sums([]byte(newBinary)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	executable := filepath.Join(t.TempDir(), "codeflower-gardener")
	if err := os.WriteFile(executable, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := new(strings.Builder)
	return &updater{
		client:      server.Client(),
		latestURL:   server.URL + "/releases/latest",
		downloadURL: server.URL + "/download/%s",
		goos:        "linux",
		goarch:      "amd64",
		current:     current,
		executable:  executable,
		out:         out,
	}, executable, out
}

func validSums(binary []byte) string {
	sum := sha256.Sum256(binary)
	return hex.EncodeToString(sum[:]) + "  codeflower-gardener-v0.2.0-darwin-arm64\n" +
		hex.EncodeToString(sum[:]) + "  codeflower-gardener-v0.2.0-linux-amd64\n"
}

func TestUpdateReplacesTheBinaryWithTheLatestRelease(t *testing.T) {
	u, executable, out := testUpdater(t, "v0.1.0", validSums)
	updated, err := u.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(executable)
	info, _ := os.Stat(executable)
	if !updated || string(content) != newBinary || info.Mode().Perm() != 0o755 {
		t.Fatalf("updated %v, binary %q, mode %v", updated, content, info.Mode())
	}
	if !strings.Contains(out.String(), "Updated codeflower-gardener v0.1.0 to v0.2.0") {
		t.Fatalf("output: %s", out)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(executable), ".codeflower-gardener-update-*")); len(leftovers) > 0 {
		t.Fatalf("left %v", leftovers)
	}
}

func TestUpdateKeepsTheLatestRelease(t *testing.T) {
	u, executable, out := testUpdater(t, "v0.2.0", validSums)
	updated, err := u.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(executable)
	if updated || string(content) != "old binary" || !strings.Contains(out.String(), "v0.2.0 is the latest release") {
		t.Fatalf("updated %v, binary %q, output %s", updated, content, out)
	}
}

func TestUpdateRefusesABadChecksum(t *testing.T) {
	for name, sums := range map[string]func([]byte) string{
		"mismatch": func([]byte) string { return strings.Repeat("0", 64) + "  codeflower-gardener-v0.2.0-linux-amd64\n" },
		"missing":  func([]byte) string { return strings.Repeat("0", 64) + "  codeflower-gardener-v0.2.0-darwin-arm64\n" },
	} {
		t.Run(name, func(t *testing.T) {
			u, executable, _ := testUpdater(t, "v0.1.0", sums)
			if _, err := u.run(context.Background()); err == nil {
				t.Fatal("updated with a bad checksum")
			}
			if content, _ := os.ReadFile(executable); string(content) != "old binary" {
				t.Fatalf("binary replaced: %q", content)
			}
		})
	}
}

func TestUpdateCheckOnlySays(t *testing.T) {
	u, executable, out := testUpdater(t, "dev", validSums)
	if err := u.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(executable); string(content) != "old binary" {
		t.Fatalf("binary replaced: %q", content)
	}
	if !strings.Contains(out.String(), "v0.2.0 is out (this is dev)") {
		t.Fatalf("output: %s", out)
	}
}

func TestUpdateSaysWhenThereIsNoRelease(t *testing.T) {
	u, _, _ := testUpdater(t, "v0.1.0", validSums)
	u.latestURL = strings.Replace(u.latestURL, "/releases/latest", "/nowhere", 1)
	if _, err := u.latestTag(context.Background()); err == nil || !strings.Contains(err.Error(), "latest release") {
		t.Fatalf("error: %v", err)
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		latest, current string
		want            bool
	}{
		{"v0.2.0", "v0.1.0", true},
		{"v0.10.0", "v0.9.3", true},
		{"v0.1.0", "v0.1.0", false},
		{"v0.1.0", "v0.2.0", false},
		{"v0.1.0", "dev", true},
		{"v0.1.0", "v0.1.0-3-gabcdef", true},
		{"latest", "v0.1.0", false},
		{"0.2.0", "v0.1.0", false},
	} {
		if got := newer(c.latest, c.current); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.latest, c.current, got)
		}
	}
}
