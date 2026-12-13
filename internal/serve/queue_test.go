package serve

import (
	"strings"
	"testing"

	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

func queued(chat, repo string, concurrent int) run.Run {
	return run.Run{ID: chat, Repo: repo, Chat: chat, Concurrent: concurrent}
}

func newQueue(slots int) (*Queue, *recorder) {
	rec := &recorder{}
	return &Queue{Slots: slots, Start: rec.start}, rec
}

func TestQueueRunsOneRunPerChat(t *testing.T) {
	q, rec := newQueue(4)
	first := queued("pr-1", "o/r", 0)
	first.Ack, first.Senders = 10, []string{"a"}
	q.Submit(first)
	// Two more requests while it runs: one next run with both.
	second := queued("pr-1", "o/r", 0)
	second.ID, second.Ack, second.Senders = "b", 11, []string{"b"}
	third := queued("pr-1", "o/r", 0)
	third.ID, third.Ack, third.Senders = "c", 12, []string{"a"}
	q.Submit(second)
	q.Submit(third)
	if got := rec.chats(); len(got) != 1 {
		t.Fatalf("started %v", got)
	}
	if s := q.Snapshot(); len(s.Next) != 1 || len(s.Running) != 1 {
		t.Fatalf("%+v", s)
	}
	q.Done(first)
	if len(rec.started) != 2 {
		t.Fatalf("started %v", rec.chats())
	}
	next := rec.started[1]
	if next.Ack != 12 || strings.Join(next.Senders, ",") != "b,a" || len(next.Acks) != 1 || next.Acks[0] != 11 {
		t.Fatalf("merged run %+v", next)
	}
}

func TestQueueLimits(t *testing.T) {
	q, rec := newQueue(2)
	q.Submit(queued("a", "o/one", 1))
	q.Submit(queued("b", "o/one", 1)) // the repository allows one at a time
	q.Submit(queued("c", "o/two", 0))
	q.Submit(queued("d", "o/two", 0)) // the machine allows two
	if got := strings.Join(rec.chats(), ","); got != "a,c" {
		t.Fatalf("started %s", got)
	}
	q.Done(queued("c", "o/two", 0))
	if got := strings.Join(rec.chats(), ","); got != "a,c,d" {
		t.Fatalf("started %s", got)
	}
	q.Done(queued("a", "o/one", 1))
	if got := strings.Join(rec.chats(), ","); got != "a,c,d,b" {
		t.Fatalf("started %s", got)
	}
}

func TestQueueStopKeepsWhatDidNotStart(t *testing.T) {
	q, rec := newQueue(1)
	q.Submit(queued("a", "o/r", 0))
	q.Submit(queued("a", "o/r", 0)) // next run of a busy chat
	q.Submit(queued("b", "o/r", 0)) // waiting for a slot
	q.Resume(queued("c", "o/r", 0)) // its chat keeps it
	left := q.Stop()
	var ids []string
	for _, r := range left {
		ids = append(ids, r.Chat)
	}
	if strings.Join(ids, ",") != "b,a" {
		t.Fatalf("left %v", ids)
	}
	q.Done(queued("a", "o/r", 0))
	q.Submit(queued("d", "o/r", 0))
	if got := rec.chats(); len(got) != 1 {
		t.Fatalf("a stopped queue started %v", got)
	}
	if left := q.Stop(); len(left) != 1 || left[0].Chat != "d" {
		t.Fatalf("submitted after stopping: %v", left)
	}
}
