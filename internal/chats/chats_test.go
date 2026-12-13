package chats

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

func TestStore(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	if _, err := s.Get("Owner/Repo", "issue-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	chat := &Chat{ID: "issue-1", Repo: "Owner/Repo", Kind: run.KindIssue, Issue: 1, Branch: "gardener/issue-1", Agent: "claude", Created: time.Unix(1, 0).UTC()}
	if err := s.Save(chat); err != nil {
		t.Fatal(err)
	}
	if chat.Started() || s.Has("Owner/Repo", "issue-1") {
		t.Fatal("saved, not started: Has is for chats to continue")
	}
	chat.TaskFolder = "/projects/p/tasks/1"
	chat.Running = &run.Run{ID: "x", Repo: "Owner/Repo", Chat: "issue-1"}
	s.Save(chat)
	got, err := s.Get("Owner/Repo", "issue-1")
	if err != nil || !got.Started() || !s.Has("Owner/Repo", "issue-1") || got.Running == nil || got.Running.ID != "x" || got.Branch != "gardener/issue-1" {
		t.Fatalf("%v %+v", err, got)
	}
	folders, _ := s.Folders("Owner/Repo", "issue-1")
	if folders.Code() != filepath.Join(s.Root, "repos", "owner", "repo", "chats", "issue-1", "code", "Repo") || folders.Name != "Repo" {
		t.Fatalf("code %s", folders.Code())
	}
	s.Save(&Chat{ID: "pr-2", Repo: "owner/other"})
	all, err := s.List()
	if err != nil || len(all) != 2 {
		t.Fatalf("%v %d", err, len(all))
	}
	if _, err := s.Get("Owner/Repo", "issue-1"); s.Delete("Owner/Repo", "issue-1") != nil || err != nil {
		t.Fatal("delete")
	}
	if _, err := s.Get("Owner/Repo", "issue-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delete: %v", err)
	}
}

func TestNames(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	for _, bad := range [][2]string{{"owner/repo", "../x"}, {"owner/repo", "Issue-1"}, {"owner/../x", "a"}, {"owner", "a"}, {"owner/repo", ""}} {
		if _, err := s.Directory(bad[0], bad[1]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
