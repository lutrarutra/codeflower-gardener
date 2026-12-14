package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
)

// The control socket is a Unix socket in the state folder (0600) that only
// this user can reach: `codeflower-gardener run` dispatches tasks through it,
// and `codeflower-gardener status` reads the queue.

// DispatchRequest asks for a task (or doctor) of a repository.
type DispatchRequest struct {
	Repo string `json:"repo"`
	Task string `json:"task"`
}

// DispatchAnswer is what the plan decided.
type DispatchAnswer struct {
	Notes    []string `json:"notes"`
	Failures []string `json:"failures"`
	Runs     []string `json:"runs"`
	Error    string   `json:"error,omitempty"`
}

func (s *Server) controlServer() (*http.Server, net.Listener, error) {
	path := SocketPath(s.Config)
	if err := ensureSocketDirectory(path); err != nil {
		return nil, nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, nil, err
	}
	return &http.Server{Handler: s.ControlHandler(), ReadHeaderTimeout: 10 * time.Second}, listener, nil
}

// ControlHandler serves the control socket.
func (s *Server) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /dispatch", func(w http.ResponseWriter, r *http.Request) {
		var request DispatchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		answer := DispatchAnswer{}
		if !s.Config.Serves(request.Repo) {
			answer.Error = fmt.Sprintf("%s is not in %s's repos", request.Repo, s.Config.Path())
		} else {
			result, err := s.Plan(r.Context(), event.Dispatched(s.Config.Canonical(request.Repo), request.Task))
			if err != nil {
				answer.Error = err.Error()
			}
			answer.Notes, answer.Failures = result.Notes, result.Failures
			for _, run := range result.Runs {
				answer.Runs = append(answer.Runs, run.Chat)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		snapshot := s.queue.Snapshot()
		snapshot.PublicURL = s.Config.PublicURL
		_ = json.NewEncoder(w).Encode(snapshot)
	})
	return mux
}

// Control is a client of a running server's control socket.
type Control struct{ client *http.Client }

// Dial connects to the control socket of the server that uses config.
func Dial(config *hostconfig.Config) *Control {
	path := SocketPath(config)
	return &Control{client: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}}
}

// Dispatch asks the server for a task of a repository.
func (c *Control) Dispatch(ctx context.Context, repo, task string) (DispatchAnswer, error) {
	var answer DispatchAnswer
	body, _ := json.Marshal(DispatchRequest{Repo: repo, Task: task})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://gardener/dispatch", bytes.NewReader(body))
	if err != nil {
		return answer, err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return answer, fmt.Errorf("the gardener is not running here (start it with `codeflower-gardener serve`): %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(response.Body)
		return answer, fmt.Errorf("the gardener answered %d: %s", response.StatusCode, bytes.TrimSpace(data))
	}
	return answer, json.NewDecoder(response.Body).Decode(&answer)
}

// Status reads the server's queue.
func (c *Control) Status(ctx context.Context) (Snapshot, error) {
	var snapshot Snapshot
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://gardener/status", nil)
	if err != nil {
		return snapshot, err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return snapshot, fmt.Errorf("the gardener is not running here (start it with `codeflower-gardener serve`): %w", err)
	}
	defer response.Body.Close()
	return snapshot, json.NewDecoder(response.Body).Decode(&snapshot)
}
