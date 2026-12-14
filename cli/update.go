package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/serve"
)

// releaseRepository publishes the gardener's builds, as install.sh downloads them.
const releaseRepository = "lutrarutra/codeflower-gardener"

// updater replaces this binary with the latest release; the URLs are fields
// so that tests can serve the release themselves.
type updater struct {
	client *http.Client
	// latestURL redirects to the latest release's page, which ends in its tag.
	// (GitHub's API says it too, but allows 60 lookups an hour per address.)
	latestURL string
	// downloadURL is the folder of a release's files, with %s for its tag.
	downloadURL  string
	goos, goarch string
	current      string
	executable   string
	out          io.Writer
}

func newUpdater(current string, out io.Writer) (*updater, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("could not find this program's file: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	return &updater{
		client:      &http.Client{Timeout: 5 * time.Minute},
		latestURL:   "https://github.com/" + releaseRepository + "/releases/latest",
		downloadURL: "https://github.com/" + releaseRepository + "/releases/download/%s",
		goos:        runtime.GOOS,
		goarch:      runtime.GOARCH,
		current:     current,
		executable:  executable,
		out:         out,
	}, nil
}

// binaryName is the file of release tag built for this system.
func (u *updater) binaryName(tag string) string {
	return "codeflower-gardener-" + tag + "-" + u.goos + "-" + u.goarch
}

func updateCommand(version string, path func() (string, error)) *cobra.Command {
	var check bool
	command := &cobra.Command{
		Use:   "update",
		Short: "Download the latest release and replace this program with it",
		Long: `Download the latest release and replace this program with it, after checking
the download against the release's SHA256SUMS. A "codeflower-gardener serve"
that is already running keeps the old version until you restart it; its runs
resume after the restart.

With --check, only say whether a newer release is out.`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			u, err := newUpdater(version, command.OutOrStdout())
			if err != nil {
				return err
			}
			if check {
				return u.check(command.Context())
			}
			updated, err := u.run(command.Context())
			if err != nil || !updated {
				return err
			}
			if serving(command.Context(), path) {
				fmt.Fprintln(u.out, `"codeflower-gardener serve" is running the old version: restart it to use the new one. Its runs resume after the restart.`)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&check, "check", false, "only check for a newer release, without installing it")
	return command
}

// serving says whether a serve with these settings answers on its control socket.
func serving(ctx context.Context, path func() (string, error)) bool {
	file, err := path()
	if err != nil {
		return false
	}
	config, err := hostconfig.Load(file)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err = serve.Dial(config).Status(ctx)
	return err == nil
}

// check reports whether a newer release is out, without installing it.
func (u *updater) check(ctx context.Context) error {
	latest, err := u.latestTag(ctx)
	if err != nil {
		return err
	}
	if !newer(latest, u.current) {
		fmt.Fprintf(u.out, "codeflower-gardener %s is the latest release.\n", u.current)
		return nil
	}
	fmt.Fprintf(u.out, "codeflower-gardener %s is out (this is %s). Run \"codeflower-gardener update\" to install it.\n", latest, u.current)
	return nil
}

// run installs the latest release in place of this program, and says whether
// it did (not when this already is the latest).
func (u *updater) run(ctx context.Context) (bool, error) {
	latest, err := u.latestTag(ctx)
	if err != nil {
		return false, err
	}
	if !newer(latest, u.current) {
		fmt.Fprintf(u.out, "codeflower-gardener %s is the latest release.\n", u.current)
		return false, nil
	}
	base := fmt.Sprintf(u.downloadURL, latest)
	name := u.binaryName(latest)
	fmt.Fprintf(u.out, "Downloading %s…\n", name)
	binary, err := u.get(ctx, base+"/"+name)
	if err != nil {
		return false, err
	}
	sums, err := u.get(ctx, base+"/SHA256SUMS")
	if err != nil {
		return false, err
	}
	if err := checkSum(binary, sums, name); err != nil {
		return false, err
	}
	if err := replaceExecutable(u.executable, binary); err != nil {
		return false, err
	}
	fmt.Fprintf(u.out, "Updated codeflower-gardener %s to %s in %s.\n", u.current, latest, u.executable)
	return true, nil
}

// latestTag reads the latest release's tag from where its link redirects.
func (u *updater) latestTag(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, u.latestURL, nil)
	if err != nil {
		return "", err
	}
	client := *u.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("could not look up the latest release: %w", err)
	}
	response.Body.Close()
	location, err := response.Location()
	if err != nil {
		return "", fmt.Errorf("could not look up the latest release at %s: %s", u.latestURL, response.Status)
	}
	tag := location.Path[strings.LastIndex(location.Path, "/")+1:]
	if _, ok := parseRelease(tag); !ok {
		return "", fmt.Errorf("could not read the latest release's version from %s", location)
	}
	return tag, nil
}

func (u *updater) get(ctx context.Context, url string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := u.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("could not download %s: %w", url, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("could not download %s: %s", url, response.Status)
	}
	return io.ReadAll(response.Body)
}

// newer says whether the release latest should replace current. A build that
// is not a release (dev, or git describe's v1.2.3-4-gabcdef) is always replaced.
func newer(latest, current string) bool {
	l, ok := parseRelease(latest)
	if !ok {
		return false
	}
	c, ok := parseRelease(current)
	if !ok {
		return true
	}
	for i := range l {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

func parseRelease(tag string) ([3]int, bool) {
	var version [3]int
	parts := strings.Split(strings.TrimPrefix(tag, "v"), ".")
	if !strings.HasPrefix(tag, "v") || len(parts) != 3 {
		return version, false
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return version, false
		}
		version[i] = n
	}
	return version, true
}

// checkSum compares the file with its line in SHA256SUMS ("HASH  NAME").
func checkSum(file, sums []byte, name string) error {
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			sum := sha256.Sum256(file)
			if !strings.EqualFold(hex.EncodeToString(sum[:]), fields[0]) {
				return fmt.Errorf("checksum mismatch for %s", name)
			}
			return nil
		}
	}
	return fmt.Errorf("%s is not in SHA256SUMS", name)
}

// replaceExecutable puts binary in place of the file at path in one rename, so
// a running gardener keeps its file.
func replaceExecutable(path string, binary []byte) error {
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".codeflower-gardener-update-*")
	if err != nil {
		return fmt.Errorf("cannot write to %s (%w); update with the permissions you installed it with, or install it again", directory, err)
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(binary); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Chmod(temporary.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
