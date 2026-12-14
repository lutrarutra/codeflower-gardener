package serve

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/fakegh"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/plan"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
)

var secret = []byte("s3cret")

func sign(body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// recorder stands in for the worker: it records the runs the queue starts.
type recorder struct {
	mu      sync.Mutex
	started []run.Run
	resumed []bool
}

func (r *recorder) start(run run.Run, resume bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, run)
	r.resumed = append(r.resumed, resume)
}

func (r *recorder) chats() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, run := range r.started {
		out = append(out, run.Chat)
	}
	return out
}

func newServer(t *testing.T) (*Server, *recorder, *fakegh.GitHub) {
	t.Helper()
	gh := fakegh.New()
	gh.Files[config.Path] = "version: 1\ntasks:\n  deps:\n    prompt: .github/gardener/deps.md\n    schedule: \"23 10 * * *\"\n"
	gh.Files[".github/gardener/deps.md"] = "Update."
	state := t.TempDir()
	s := &Server{
		Config:  &hostconfig.Config{State: state, Repos: []string{"Owner/Repo"}, App: hostconfig.App{ID: 1, Key: "k", WebhookSecret: "s"}},
		Bot:     gh.Bot.Login,
		Secret:  secret,
		Store:   &chats.Store{Root: state},
		API:     func(string) plan.API { return gh },
		Checker: &preflight.Checker{Getenv: func(string) string { return "" }, Endpoints: map[string]string{"claude": "http://127.0.0.1:1", "codex": "http://127.0.0.1:1"}},
		Now:     func() time.Time { return gh.Now },
	}
	if err := s.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	s.queue.Start = rec.start
	return s, rec, gh
}

func deliver(s *Server, name, guid string, body []byte, signature string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	request.Header.Set("X-GitHub-Event", name)
	request.Header.Set("X-GitHub-Delivery", guid)
	request.Header.Set("X-Hub-Signature-256", signature)
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	return response
}

const labeled = `{"action":"labeled","issue":{"number":12,"title":"Crash"},"label":{"name":"gardener"},
"sender":{"login":"maintainer","type":"User"},"repository":{"full_name":"owner/repo"}}`

func TestWebhookChecksTheSignature(t *testing.T) {
	s, _, _ := newServer(t)
	body := []byte(labeled)
	for _, signature := range []string{"", "sha256=00", "sha1=" + strings.TrimPrefix(sign(body), "sha256="), sign([]byte(labeled + " "))} {
		if response := deliver(s, "issues", "g1", body, signature); response.Code != http.StatusUnauthorized {
			t.Fatalf("signature %q: %d", signature, response.Code)
		}
	}
	if len(s.events) != 0 || s.state.Seen("g1") {
		t.Fatal("an unsigned delivery was taken")
	}
	if ValidSignature(nil, body, sign(body)) {
		t.Fatal("no secret accepts nothing")
	}
}

func TestWebhookQueuesAnEventOnce(t *testing.T) {
	s, _, _ := newServer(t)
	body := []byte(labeled)
	response := deliver(s, "issues", "g1", body, sign(body))
	if response.Code != http.StatusAccepted || len(s.events) != 1 {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	e := <-s.events
	if e.Kind != event.IssueLabeled || e.Repo != "Owner/Repo" || e.Number != 12 || e.Sender.Login != "maintainer" {
		t.Fatalf("event %+v", e)
	}
	// GitHub sends again (or someone redelivers): handled before.
	if response := deliver(s, "issues", "g1", body, sign(body)); response.Code != http.StatusOK || len(s.events) != 0 {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	// The deliveries seen survive a restart.
	again, err := loadState(s.StatePath())
	if err != nil || !again.Seen("g1") {
		t.Fatalf("%v %+v", err, again)
	}
}

func TestWebhookIgnoresWhatItDoesNotServe(t *testing.T) {
	s, _, _ := newServer(t)
	ping := []byte(`{"zen":"hi","hook_id":1}`)
	if response := deliver(s, "ping", "p", ping, sign(ping)); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "pong") {
		t.Fatalf("ping: %d %s", response.Code, response.Body)
	}
	other := []byte(strings.Replace(labeled, "owner/repo", "someone/else", 1))
	if response := deliver(s, "issues", "o", other, sign(other)); response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), "not served") {
		t.Fatalf("other repo: %d %s", response.Code, response.Body)
	}
	push := []byte(`{"ref":"refs/heads/main","repository":{"full_name":"owner/repo"}}`)
	if response := deliver(s, "push", "x", push, sign(push)); response.Code != http.StatusAccepted {
		t.Fatalf("push: %d", response.Code)
	}
	if len(s.events) != 0 {
		t.Fatal("queued")
	}
	if response := deliver(s, "issues", "bad", []byte("{"), sign([]byte("{"))); response.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON: %d", response.Code)
	}
}

func TestDispatchOverTheControlSocket(t *testing.T) {
	s, rec, _ := newServer(t)
	server := httptest.NewServer(s.ControlHandler())
	defer server.Close()
	post := func(request DispatchRequest) DispatchAnswer {
		body, _ := json.Marshal(request)
		response, err := http.Post(server.URL+"/dispatch", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var answer DispatchAnswer
		if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	answer := post(DispatchRequest{Repo: "owner/repo", Task: "deps"})
	if answer.Error != "" || len(answer.Runs) != 1 || !strings.HasPrefix(answer.Runs[0], "task-deps-") {
		t.Fatalf("%+v", answer)
	}
	if got := rec.chats(); len(got) != 1 || got[0] != answer.Runs[0] {
		t.Fatalf("started %v", got)
	}
	if answer := post(DispatchRequest{Repo: "someone/else", Task: "deps"}); !strings.Contains(answer.Error, "not in") {
		t.Fatalf("%+v", answer)
	}
	if answer := post(DispatchRequest{Repo: "owner/repo", Task: "nope"}); !strings.Contains(answer.Error, "no task") {
		t.Fatalf("%+v", answer)
	}
}

func TestStatusSaysTheAddressServeRunsWith(t *testing.T) {
	s, _, _ := newServer(t)
	s.Config.PublicURL = "https://quick.trycloudflare.com"
	server := httptest.NewServer(s.ControlHandler())
	defer server.Close()
	response, err := http.Get(server.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var snapshot Snapshot
	if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil || snapshot.PublicURL != s.Config.PublicURL {
		t.Fatalf("%+v, %v", snapshot, err)
	}
}

func TestScheduleTicks(t *testing.T) {
	s, rec, gh := newServer(t)
	// First start: only the current minute, which is the task's.
	s.tick(context.Background())
	if got := rec.chats(); len(got) != 1 {
		t.Fatalf("started %v", got)
	}
	// The same minute again runs nothing; a day later, after a stop that
	// spanned the slot, it runs once.
	s.tick(context.Background())
	gh.Now = gh.Now.Add(24*time.Hour + 30*time.Minute)
	s.tick(context.Background())
	if got := rec.chats(); len(got) != 2 {
		t.Fatalf("started %v", got)
	}
	tick, up := s.state.Last()
	if !tick.Equal(gh.Now.Truncate(time.Minute)) || !up.Equal(gh.Now) {
		t.Fatalf("tick %s, up %s", tick, up)
	}
}

func TestRecoverResumesInterruptedRuns(t *testing.T) {
	s, rec, _ := newServer(t)
	interrupted := run.Run{ID: "a", Repo: "Owner/Repo", Kind: run.KindIssue, Chat: "issue-1"}
	if err := s.Store.Save(&chats.Chat{ID: "issue-1", Repo: "Owner/Repo", TaskFolder: "/t", Running: &interrupted}); err != nil {
		t.Fatal(err)
	}
	s.state.Queue([]run.Run{{ID: "b", Repo: "Owner/Repo", Kind: run.KindFollowUp, Chat: "pr-2"}, {ID: "c", Repo: "gone/repo", Chat: "pr-3"}})
	s.recover()
	if got := strings.Join(rec.chats(), ","); got != "issue-1,pr-2" {
		t.Fatalf("started %s", got)
	}
	if !rec.resumed[0] || rec.resumed[1] {
		t.Fatalf("resumed %v", rec.resumed)
	}
	if len(s.state.Unqueue()) != 0 {
		t.Fatal("the kept runs stay kept")
	}
}

func TestStatePath(t *testing.T) {
	s, _, _ := newServer(t)
	if filepath.Dir(s.StatePath()) != s.Config.State || filepath.Base(SocketPath(s.Config)) != "serve.sock" {
		t.Fatal(s.StatePath())
	}
}
