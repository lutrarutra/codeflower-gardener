package serve

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

// State is what the server keeps between starts (state.json).
type State struct {
	// Deliveries are the webhook deliveries handled, by GUID, with when;
	// GitHub may send one twice, and a redelivery has the same GUID.
	Deliveries map[string]time.Time `json:"deliveries"`
	// LastTick is the last minute the scheduler looked at.
	LastTick time.Time `json:"last_tick"`
	// LastUp is when the server was last known to be running: missed
	// deliveries are looked for from a little before it.
	LastUp time.Time `json:"last_up"`
	// Queued are runs that waited in the queue when the server stopped.
	Queued []run.Run `json:"queued,omitempty"`

	path string
	mu   sync.Mutex
}

// keepDeliveries is how long handled deliveries are remembered; GitHub
// keeps its delivery log for three days.
const keepDeliveries = 7 * 24 * time.Hour

func loadState(path string) (*State, error) {
	s := &State{Deliveries: map[string]time.Time{}, path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.Deliveries == nil {
		s.Deliveries = map[string]time.Time{}
	}
	return s, nil
}

// Seen reports whether a delivery was handled.
func (s *State) Seen(guid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.Deliveries[guid]
	return ok
}

// Take records a delivery as handled, unless it was: false means it was
// handled before.
func (s *State) Take(guid string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Deliveries[guid]; ok {
		return false
	}
	s.Deliveries[guid] = now
	return true
}

// Forget undoes Take (a delivery the server could not queue).
func (s *State) Forget(guid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Deliveries, guid)
}

// Queue keeps runs for the next start.
func (s *State) Queue(runs []run.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Queued = append(s.Queued, runs...)
}

// Unqueue returns and forgets the kept runs.
func (s *State) Unqueue() []run.Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs := s.Queued
	s.Queued = nil
	return runs
}

// Tick records the scheduler's last minute and that the server is up.
func (s *State) Tick(tick, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastTick, s.LastUp = tick, now
}

// Last returns LastTick and LastUp.
func (s *State) Last() (time.Time, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.LastTick, s.LastUp
}

// Save writes the state, forgetting old deliveries.
func (s *State) Save(now time.Time) error {
	s.mu.Lock()
	for guid, at := range s.Deliveries {
		if now.Sub(at) > keepDeliveries {
			delete(s.Deliveries, guid)
		}
	}
	data, err := json.MarshalIndent(s, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(s.path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(append(data, '\n')); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), s.path)
}
