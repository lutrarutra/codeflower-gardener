// Package workspace is a chat's git side: the agent's clone, mounted into the
// sandbox, and the gardener's own git directory for it, never mounted.
//
// The agent can change everything in its clone, its .git too (hooks,
// core.fsmonitor, filters), and running git there would run what it wrote on
// this machine. So the gardener never runs git with the clone's .git: it
// fetches, checks out, stages, commits and pushes with its own git directory
// (trusted.git) over the clone's files, and gives the agent a fresh copy of
// that directory as the clone's .git before each run. GitHub's token reaches
// git only through the environment of the commands that fetch or push.
package workspace

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lutrarutra/codeflower-gardener/internal/chats"
)

// BranchPrefix starts every branch the gardener pushes; Push refuses others.
const BranchPrefix = "gardener/"

// Workspace is one chat's clone and git directory.
type Workspace struct {
	Folders chats.Folders
	// Remote is the repository's URL (https://github.com/OWNER/NAME.git), or
	// a path in tests.
	Remote string
	// Token gives the installation token for fetches and pushes; nil for
	// remotes that need none.
	Token func(ctx context.Context) (string, error)
	Log   io.Writer
}

// git runs git with the trusted git directory over the clone's files.
// Nothing from the clone configures it: no hooks, no fsmonitor.
func (w *Workspace) git(ctx context.Context, env []string, args ...string) (string, error) {
	out, err := w.gitBytes(ctx, env, args...)
	return strings.TrimSpace(string(out)), err
}

func (w *Workspace) gitBytes(ctx context.Context, env []string, args ...string) ([]byte, error) {
	full := append([]string{
		"--git-dir=" + w.Folders.TrustedGit(), "--work-tree=" + w.Folders.Code(),
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.quotepath=off",
		"-c", "core.autocrlf=false", "-c", "safe.directory=*",
	}, args...)
	return run(ctx, "", append(env, "GIT_TERMINAL_PROMPT=0"), full...)
}

func run(ctx context.Context, directory string, env []string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = directory
	command.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		name := args[0]
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") {
				name = arg
				break
			}
		}
		return nil, fmt.Errorf("git %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// auth is the environment that gives git the token for the remote, without
// it ever being written to a config file or a command line.
func (w *Workspace) auth(ctx context.Context) ([]string, error) {
	if w.Token == nil {
		return nil, nil
	}
	token, err := w.Token(ctx)
	if err != nil {
		return nil, err
	}
	header := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=" + header}, nil
}

// init creates the trusted git directory.
func (w *Workspace) init(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(w.Folders.TrustedGit(), "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(w.Folders.Code(), 0o755); err != nil {
		return err
	}
	if _, err := run(ctx, "", nil, "init", "--quiet", "--bare", w.Folders.TrustedGit()); err != nil {
		return err
	}
	_, err := w.git(ctx, nil, "config", "core.bare", "false")
	return err
}

// Fetch brings branches into the trusted git directory as
// refs/remotes/origin/BRANCH and returns their head commits. A branch the
// remote does not have is an error.
func (w *Workspace) Fetch(ctx context.Context, branches ...string) (map[string]string, error) {
	if err := w.init(ctx); err != nil {
		return nil, err
	}
	env, err := w.auth(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{"fetch", "--quiet", "--no-tags", "--prune", w.Remote}
	for _, branch := range branches {
		args = append(args, "+refs/heads/"+branch+":refs/remotes/origin/"+branch)
	}
	if _, err := w.git(ctx, env, args...); err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for _, branch := range branches {
		sha, err := w.git(ctx, nil, "rev-parse", "--verify", "refs/remotes/origin/"+branch+"^{commit}")
		if err != nil {
			return nil, err
		}
		heads[branch] = sha
	}
	return heads, nil
}

// Prepare puts the clone's files at a commit, removing what earlier runs left
// that git does not ignore, and gives the clone a fresh copy of the trusted
// git directory as its .git, on a branch of that name, so the agent can use
// git log and diff (origin/BRANCH are the fetched branches).
func (w *Workspace) Prepare(ctx context.Context, commit, branch string) error {
	if err := w.init(ctx); err != nil {
		return err
	}
	if _, err := w.git(ctx, nil, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
		return err
	}
	if _, err := w.git(ctx, nil, "clean", "-ffdq"); err != nil {
		return err
	}
	agentGit := filepath.Join(w.Folders.Code(), ".git")
	if err := os.RemoveAll(agentGit); err != nil {
		return err
	}
	if err := copyTree(w.Folders.TrustedGit(), agentGit); err != nil {
		return err
	}
	agent := func(args ...string) error {
		_, err := run(ctx, "", []string{"GIT_TERMINAL_PROMPT=0"}, append([]string{
			"--git-dir=" + agentGit, "--work-tree=" + w.Folders.Code(), "-c", "core.hooksPath=/dev/null", "-c", "safe.directory=*",
		}, args...)...)
		return err
	}
	for _, step := range [][]string{
		{"config", "remote.origin.url", publicURL(w.Remote)},
		{"config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"update-ref", "refs/heads/" + branch, commit},
		{"symbolic-ref", "HEAD", "refs/heads/" + branch},
		{"reset", "--quiet"},
	} {
		if err := agent(step...); err != nil {
			return err
		}
	}
	return nil
}

// publicURL is the remote as the agent's clone names it: never with
// credentials.
func publicURL(remote string) string {
	if i := strings.Index(remote, "@"); i > 0 && strings.HasPrefix(remote, "https://") {
		return "https://" + remote[i+1:]
	}
	return remote
}

// Changes are what the agent changed since a commit.
type Changes struct {
	Patch []byte
	Files []string
}

// Collect stages everything the agent changed in the clone (committed or
// not) with the trusted git directory, and returns the patch against base.
// A git repository the agent made inside the clone is refused: staging it
// would read its .git.
func (w *Workspace) Collect(ctx context.Context, base string) (Changes, error) {
	nested, err := w.nestedRepositories(ctx)
	if err != nil {
		return Changes{}, err
	}
	if len(nested) > 0 {
		return Changes{}, fmt.Errorf("the agent made git repositories inside the clone (%s), which the gardener does not publish", strings.Join(nested, ", "))
	}
	if _, err := w.git(ctx, nil, "add", "--all"); err != nil {
		return Changes{}, err
	}
	patch, err := w.gitBytes(ctx, nil, "diff", "--cached", "--binary", base)
	if err != nil {
		return Changes{}, err
	}
	changes := Changes{Patch: patch}
	if names, err := w.git(ctx, nil, "diff", "--cached", "--name-only", base); err == nil && names != "" {
		changes.Files = strings.Split(names, "\n")
	}
	return changes, nil
}

// nestedRepositories are .git entries below the clone's top that git does
// not ignore.
func (w *Workspace) nestedRepositories(ctx context.Context) ([]string, error) {
	root := w.Folders.Code()
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() != ".git" {
			return nil
		}
		if path == filepath.Join(root, ".git") {
			return fs.SkipDir
		}
		relative, _ := filepath.Rel(root, path)
		found = append(found, relative)
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, path := range found {
		// Staging reads the .git of a folder git does not ignore;
		// check-ignore exits 1 for such a folder (and 128 on errors, which
		// count the same).
		folder := filepath.ToSlash(filepath.Dir(path)) + "/"
		if _, err := w.git(ctx, nil, "check-ignore", "--quiet", "--no-index", folder); err != nil {
			kept = append(kept, filepath.ToSlash(path))
		}
	}
	return kept, nil
}

// Commit commits what Collect staged, as the gardener, and returns the
// commit.
func (w *Workspace) Commit(ctx context.Context, message, name, email string) (string, error) {
	env := []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email, "GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email}
	if _, err := w.git(ctx, env, "commit", "--quiet", "--no-verify", "--no-gpg-sign", "-m", message); err != nil {
		return "", err
	}
	return w.git(ctx, nil, "rev-parse", "HEAD")
}

// ErrNotGardenerBranch is Push's answer for a branch outside gardener/.
var ErrNotGardenerBranch = errors.New("the gardener only pushes branches that start with " + BranchPrefix)

// Push pushes the current commit to a gardener branch.
func (w *Workspace) Push(ctx context.Context, branch string, force bool) error {
	if !strings.HasPrefix(branch, BranchPrefix) || strings.Contains(branch, "..") {
		return fmt.Errorf("%w (not %s)", ErrNotGardenerBranch, branch)
	}
	env, err := w.auth(ctx)
	if err != nil {
		return err
	}
	args := []string{"push", "--quiet", "--no-verify", w.Remote, "HEAD:refs/heads/" + branch}
	if force {
		args = []string{"push", "--quiet", "--no-verify", "--force", w.Remote, "HEAD:refs/heads/" + branch}
	}
	_, err = w.git(ctx, env, args...)
	return err
}

// RemoteHead is a branch's head commit on the remote, "" when it has none.
func (w *Workspace) RemoteHead(ctx context.Context, branch string) (string, error) {
	env, err := w.auth(ctx)
	if err != nil {
		return "", err
	}
	out, err := w.git(ctx, env, "ls-remote", w.Remote, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	if fields := strings.Fields(out); len(fields) > 0 {
		return fields[0], nil
	}
	return "", nil
}

// Commits lists the commits in to that from lacks, one line each (short
// commit, author, subject), oldest first. Empty when from is empty or not
// known here.
func (w *Workspace) Commits(ctx context.Context, from, to string) string {
	if from == "" || from == to {
		return ""
	}
	out, err := w.git(ctx, nil, "log", "--reverse", "--format=%h %an: %s", from+".."+to)
	if err != nil {
		return ""
	}
	return out
}

// copyTree copies a folder of regular files and folders (a git directory
// the gardener made; it has no links).
func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(from, path)
		target := filepath.Join(to, relative)
		switch {
		case entry.IsDir():
			return os.MkdirAll(target, 0o755)
		case !entry.Type().IsRegular():
			return nil
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close()
		destination, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(destination, source); err != nil {
			destination.Close()
			return err
		}
		return destination.Close()
	})
}
