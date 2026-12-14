// Package chats keeps the gardener's chats: one per issue, scheduled run or
// pull request whose chat was lost. A chat is a code flower task session in
// the repository's project, plus a folder here with what the gardener needs
// to continue it: the agent's clone, the gardener's own git directory for
// that clone, the files the agent reads, and its output.
package chats

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/prompt"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// Chat is what the gardener records about a chat (chat.json).
type Chat struct {
	ID   string `json:"id"`
	Repo string `json:"repo"`
	// Kind is the kind of the run that started it: task, issue or reply.
	Kind  string `json:"kind"`
	Task  string `json:"task,omitempty"`
	Issue int    `json:"issue,omitempty"`
	// PR is the pull request the chat's work is on, once there is one.
	PR int `json:"pr,omitempty"`
	// Branch is the branch the chat pushes to.
	Branch string `json:"branch"`
	// Agent, Model and Effort are what the chat started with; follow-ups
	// keep the agent.
	Agent  string `json:"agent"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// TaskFolder is the code flower task folder (PROJECT/tasks/ID) once the
	// first run started it; follow-ups continue it.
	TaskFolder string `json:"task_folder,omitempty"`
	// Head is the commit the chat's branch was at when its last run ended
	// (what the gardener pushed), to tell people's commits from its own.
	Head string `json:"head,omitempty"`
	// Since is when the last run began: what was said after it is new to
	// the agent.
	Since    time.Time `json:"since"`
	Created  time.Time `json:"created"`
	Attempts int       `json:"attempts"`
	// Running is the run going on, kept so that a restarted gardener can
	// finish it.
	Running *run.Run `json:"running,omitempty"`
}

// Started reports whether the chat's session exists to be continued (or is
// being started by a run going on).
func (c *Chat) Started() bool { return c.TaskFolder != "" || c.Running != nil }

// Store keeps chats under a state folder.
type Store struct {
	Root string
	mu   sync.Mutex
}

var (
	idPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	repoPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
)

// Directory is a chat's folder.
func (s *Store) Directory(repo, id string) (string, error) {
	if !repoPattern.MatchString(repo) || !idPattern.MatchString(id) || strings.Contains(repo, "..") {
		return "", fmt.Errorf("chat %q of %q: bad name", id, repo)
	}
	owner, name, _ := strings.Cut(strings.ToLower(repo), "/")
	return filepath.Join(s.Root, "repos", owner, name, "chats", id), nil
}

// Folders are the paths of one chat.
type Folders struct {
	Root string
	// Name is the repository's name, the clone's folder name (mounted at
	// /data/code/NAME).
	Name string
}

// Folders returns a chat's paths.
func (s *Store) Folders(repo, id string) (Folders, error) {
	directory, err := s.Directory(repo, id)
	if err != nil {
		return Folders{}, err
	}
	_, name, _ := strings.Cut(repo, "/")
	return Folders{Root: directory, Name: name}, nil
}

// Code is the agent's clone, mounted into the sandbox.
func (f Folders) Code() string { return filepath.Join(f.Root, "code", f.Name) }

// TrustedGit is the gardener's git directory for the clone, never mounted:
// patches are made and commits pushed with it, never with the clone's own
// .git, which the agent can change.
func (f Folders) TrustedGit() string { return filepath.Join(f.Root, "trusted.git") }

// Context holds the files the agent reads (mounted read-only at
// /data/input/context).
func (f Folders) Context() string { return filepath.Join(f.Root, prompt.ContextFolder) }

// Output is where the agent writes summary.md and result.json (mounted at
// /data/output/gardener).
func (f Folders) Output() string { return filepath.Join(f.Root, prompt.OutputFolder) }

// Work holds the gardener's files for a run: the prompt, codeflower's config,
// the allowlist, the result.
func (f Folders) Work() string { return filepath.Join(f.Root, "work") }

// Log is the chat's log of codeflower's and git's output.
func (f Folders) Log() string { return filepath.Join(f.Root, "log") }

func (f Folders) record() string { return filepath.Join(f.Root, "chat.json") }

// Get reads a chat; os.ErrNotExist when there is none.
func (s *Store) Get(repo, id string) (*Chat, error) {
	folders, err := s.Folders(repo, id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return read(folders.record())
}

func read(path string) (*Chat, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var chat Chat
	if err := json.Unmarshal(data, &chat); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &chat, nil
}

// Has reports whether a chat exists and was started.
func (s *Store) Has(repo, id string) bool {
	chat, err := s.Get(repo, id)
	return err == nil && chat.Started()
}

// Save writes a chat's record.
func (s *Store) Save(chat *Chat) error {
	folders, err := s.Folders(chat.Repo, chat.ID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(folders.Root, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(chat, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomically(folders.record(), append(data, '\n'))
}

// Delete removes a chat's folder (its code flower session stays in the
// project).
func (s *Store) Delete(repo, id string) error {
	directory, err := s.Directory(repo, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.RemoveAll(directory)
}

// DeleteKeepingLog removes a chat's folder like Delete, but first moves its
// log to the repository's failed/ folder as RUN.log, so that the reason a
// chat never started can still be read. It returns the log's new path ("" when
// there was none).
func (s *Store) DeleteKeepingLog(repo, id, run string) (string, error) {
	directory, err := s.Directory(repo, id)
	if err != nil {
		return "", err
	}
	if !idPattern.MatchString(run) {
		return "", fmt.Errorf("run %q: bad name", run)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := ""
	if _, err := os.Stat(filepath.Join(directory, "log")); err == nil {
		failed := filepath.Join(filepath.Dir(filepath.Dir(directory)), "failed")
		if err := os.MkdirAll(failed, 0o700); err != nil {
			return "", err
		}
		kept = filepath.Join(failed, run+".log")
		if err := os.Rename(filepath.Join(directory, "log"), kept); err != nil {
			return "", err
		}
	}
	return kept, os.RemoveAll(directory)
}

// List returns every chat, oldest first.
func (s *Store) List() ([]*Chat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	paths, err := filepath.Glob(filepath.Join(s.Root, "repos", "*", "*", "chats", "*", "chat.json"))
	if err != nil {
		return nil, err
	}
	var all []*Chat
	for _, path := range paths {
		chat, err := read(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		all = append(all, chat)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Created.Before(all[j].Created) })
	return all, nil
}

func writeAtomically(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
