package serve

import (
	"sync"

	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// Queue orders runs: one at a time per chat, at most the run's Concurrent
// at a time per repository, and at most Slots on the machine. A run for a chat that is
// busy waits, and later ones for it are folded into it: the chat reads
// everything said since its last run, so one run answers them all.
type Queue struct {
	Slots int
	// Start starts a run without blocking (the queue's lock is held), and
	// calls Done from another goroutine when the run is over.
	Start func(r run.Run, resume bool)

	mu      sync.Mutex
	active  int
	perRepo map[string]int
	running map[string]bool
	// waiting are runs ready to start, in order; pending is the next run of
	// a chat that is busy.
	waiting []item
	pending map[string]*item
	stopped bool
}

type item struct {
	run    run.Run
	resume bool
}

func key(r run.Run) string { return r.Repo + "/" + r.Chat }

// Submit queues a run.
func (q *Queue) Submit(r run.Run) { q.submit(item{run: r}) }

// Resume queues a run a stopped gardener left unfinished.
func (q *Queue) Resume(r run.Run) { q.submit(item{run: r, resume: true}) }

func (q *Queue) submit(it item) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped {
		q.waiting = append(q.waiting, it)
		return
	}
	if q.perRepo == nil {
		q.perRepo, q.running, q.pending = map[string]int{}, map[string]bool{}, map[string]*item{}
	}
	k := key(it.run)
	if q.running[k] {
		if next := q.pending[k]; next != nil {
			next.run.Merge(it.run)
		} else {
			q.pending[k] = &it
		}
		return
	}
	for index := range q.waiting {
		// A resumed run goes on as it was; a request after it waits.
		if key(q.waiting[index].run) == k && !q.waiting[index].resume {
			q.waiting[index].run.Merge(it.run)
			return
		}
	}
	q.waiting = append(q.waiting, it)
	q.dispatch()
}

// dispatch starts what may start; the lock is held.
func (q *Queue) dispatch() {
	if q.stopped {
		return
	}
	slots := q.Slots
	if slots <= 0 {
		slots = 1
	}
	for index := 0; index < len(q.waiting) && q.active < slots; {
		it := q.waiting[index]
		k, repo := key(it.run), it.run.Repo
		if q.running[k] || (it.run.Concurrent > 0 && q.perRepo[repo] >= it.run.Concurrent) {
			index++
			continue
		}
		q.waiting = append(q.waiting[:index], q.waiting[index+1:]...)
		q.running[k] = true
		q.active++
		q.perRepo[repo]++
		q.Start(it.run, it.resume)
	}
}

// Done marks a run over and starts what waited for it.
func (q *Queue) Done(r run.Run) {
	q.mu.Lock()
	defer q.mu.Unlock()
	k := key(r)
	delete(q.running, k)
	q.active--
	q.perRepo[r.Repo]--
	if next := q.pending[k]; next != nil {
		delete(q.pending, k)
		// A chat's next run goes before runs that came later.
		q.waiting = append([]item{*next}, q.waiting...)
	}
	q.dispatch()
}

// Stop starts nothing more and returns the runs that were not started
// (a run of a busy chat included), to keep for the next start.
func (q *Queue) Stop() []run.Run {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stopped = true
	var left []run.Run
	for _, it := range q.waiting {
		if !it.resume {
			left = append(left, it.run)
		}
	}
	for _, it := range q.pending {
		left = append(left, it.run)
	}
	q.waiting, q.pending = nil, map[string]*item{}
	return left
}

// Snapshot is what the queue holds, for `codeflower-gardener status`.
type Snapshot struct {
	Running []string `json:"running"`
	Waiting []string `json:"waiting"`
	Next    []string `json:"next"`
	// PublicURL is the address serve runs with (serve.yml's, or
	// --public-url's), so that doctor checks the webhook against it.
	PublicURL string `json:"public_url,omitempty"`
}

// Snapshot lists the chats running, waiting, and with a run after the one
// going on.
func (q *Queue) Snapshot() Snapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	var s Snapshot
	for k := range q.running {
		s.Running = append(s.Running, k)
	}
	for _, it := range q.waiting {
		s.Waiting = append(s.Waiting, key(it.run))
	}
	for k := range q.pending {
		s.Next = append(s.Next, k)
	}
	return s
}
