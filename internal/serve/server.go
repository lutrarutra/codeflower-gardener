// Package serve is the gardener's server: it takes the App's webhooks,
// plans the runs they ask for, runs scheduled tasks, and works through the
// queue of runs, each a chat of the repository's code flower project.
package serve

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/appauth"
	"github.com/lutrarutra/codeflower-gardener/internal/chats"
	"github.com/lutrarutra/codeflower-gardener/internal/event"
	"github.com/lutrarutra/codeflower-gardener/internal/hostconfig"
	"github.com/lutrarutra/codeflower-gardener/internal/plan"
	"github.com/lutrarutra/codeflower-gardener/internal/preflight"
	"github.com/lutrarutra/codeflower-gardener/internal/run"
	"github.com/lutrarutra/codeflower-gardener/internal/worker"
)

// Server is the gardener on one machine.
type Server struct {
	Config *hostconfig.Config
	// App is nil in tests that do not reach GitHub's App endpoints.
	App    *appauth.App
	Bot    string
	Secret []byte
	Store  *chats.Store
	Worker *worker.Worker
	// API is a repository's client for planning.
	API     func(repo string) plan.API
	Checker *preflight.Checker
	Now     func() time.Time
	Log     io.Writer

	state  *State
	queue  *Queue
	events chan event.Event
	runs   sync.WaitGroup
	ctx    context.Context
}

// maxBody is the largest webhook payload GitHub sends.
const maxBody = 25 << 20

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		fmt.Fprintf(s.Log, "%s %s\n", s.now().UTC().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	}
}

// StatePath is the server's state file.
func (s *Server) StatePath() string { return filepath.Join(s.Config.StateDirectory(), "state.json") }

// SocketPath is the control socket `codeflower-gardener run` talks to.
func SocketPath(config *hostconfig.Config) string {
	return filepath.Join(config.StateDirectory(), "serve.sock")
}

// Prepare loads the state and makes the queue; Run calls it, tests may call
// it alone.
func (s *Server) Prepare(ctx context.Context) error {
	state, err := loadState(s.StatePath())
	if err != nil {
		return fmt.Errorf("reading %s: %w", s.StatePath(), err)
	}
	s.state, s.ctx = state, ctx
	s.events = make(chan event.Event, 1000)
	s.queue = &Queue{Slots: s.Config.Workers(), Start: s.start}
	return nil
}

// Run serves until ctx ends: the webhook server, the control socket, the
// scheduler and the queue. Runs going on when it ends are interrupted; the
// next start continues them.
func (s *Server) Run(ctx context.Context) error {
	if err := s.Prepare(ctx); err != nil {
		return err
	}
	if err := s.pointWebhook(ctx); err != nil {
		s.logf("could not point the App's webhook at %s: %v", s.Config.PublicURL, err)
	}
	s.recover()

	listener, err := net.Listen("tcp", s.Config.ListenAddress())
	if err != nil {
		return err
	}
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute}
	control, controlListener, err := s.controlServer()
	if err != nil {
		listener.Close()
		return err
	}
	errs := make(chan error, 2)
	go func() { errs <- server.Serve(listener) }()
	go func() { errs <- control.Serve(controlListener) }()
	go s.planLoop(ctx)
	_, lastUp := s.state.Last()
	go s.catchUp(ctx, lastUp)
	go s.scheduleLoop(ctx)
	s.logf("serving %s on %s (webhook %s/webhook); %d run(s) at once", strings.Join(s.Config.Repos, ", "), listener.Addr(), s.Config.PublicURL, s.Config.Workers())

	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	// Runs not started yet wait for the next start.
	s.state.Queue(s.queue.Stop())
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdown)
	_ = control.Shutdown(shutdown)
	s.runs.Wait()
	// And what planning queued meanwhile.
	s.state.Queue(s.queue.Stop())
	_ = s.state.Save(s.now())
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// pointWebhook sets the App's webhook to PublicURL/webhook when it points
// elsewhere (a quick tunnel's address changes with every start).
func (s *Server) pointWebhook(ctx context.Context) error {
	if s.App == nil || s.Config.PublicURL == "" {
		return nil
	}
	want := strings.TrimSuffix(s.Config.PublicURL, "/") + "/webhook"
	hook, err := s.App.Hook(ctx)
	if err != nil {
		return err
	}
	if hook.URL == want && hook.ContentType == "json" {
		return nil
	}
	if err := s.App.SetHookURL(ctx, want); err != nil {
		return err
	}
	s.logf("pointed the App's webhook at %s", want)
	return nil
}

// recover queues the runs a stopped server left unfinished or had not
// started.
func (s *Server) recover() {
	all, err := s.Store.List()
	if err != nil {
		s.logf("listing chats: %v", err)
	}
	for _, chat := range all {
		if chat.Running != nil && s.Config.Serves(chat.Repo) {
			s.logf("%s: continuing chat %s, interrupted when the gardener stopped", chat.Repo, chat.ID)
			s.queue.Resume(*chat.Running)
		}
	}
	for _, r := range s.state.Unqueue() {
		if s.Config.Serves(r.Repo) {
			s.queue.Submit(r)
		}
	}
}

// start starts one run (the queue's Start): counted before its goroutine
// starts, so that stopping waits for it.
func (s *Server) start(r run.Run, resume bool) {
	s.runs.Add(1)
	go func() {
		defer s.runs.Done()
		defer s.queue.Done(r)
		s.do(r, resume)
	}()
}

func (s *Server) do(r run.Run, resume bool) {
	s.logf("%s: %s run %s in chat %s starts", r.Repo, r.Kind, r.ID, r.Chat)
	outcome, err := s.Worker.Do(s.ctx, r, resume)
	switch {
	case errors.Is(err, worker.ErrInterrupted):
		s.logf("%s: run %s interrupted; the next start continues it", r.Repo, r.ID)
	case err != nil:
		s.logf("%s: run %s failed: %v", r.Repo, r.ID, err)
	default:
		s.logf("%s: run %s: %s", r.Repo, r.ID, firstLine(outcome.Message))
	}
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

// Handler serves the webhook (POST /webhook) and a health check
// (GET /healthz).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("POST /webhook", s.webhook)
	return mux
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		http.Error(w, "reading the body", http.StatusBadRequest)
		return
	}
	if len(body) > maxBody {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !ValidSignature(s.Secret, body, r.Header.Get("X-Hub-Signature-256")) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	name, guid := r.Header.Get("X-GitHub-Event"), r.Header.Get("X-GitHub-Delivery")
	if name == "ping" {
		fmt.Fprintln(w, "pong")
		return
	}
	e, err := event.Parse(name, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if e.Kind == event.Unsupported {
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintln(w, "not an event the gardener acts on")
		return
	}
	if !s.Config.Serves(e.Repo) {
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, "%s is not served here\n", e.Repo)
		return
	}
	e.Repo = s.Config.Canonical(e.Repo)
	if guid != "" && !s.state.Take(guid, s.now()) {
		fmt.Fprintln(w, "handled before")
		return
	}
	select {
	case s.events <- e:
		_ = s.state.Save(s.now())
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintln(w, "queued")
	default:
		// GitHub records the failure; the next start redelivers it.
		s.state.Forget(guid)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}
}

// ValidSignature checks GitHub's X-Hub-Signature-256 header: the body's
// HMAC-SHA256 with the webhook's secret.
func ValidSignature(secret, body []byte, header string) bool {
	given, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(secret) == 0 {
		return false
	}
	signature, err := hex.DecodeString(given)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(signature, mac.Sum(nil))
}

// planLoop plans the webhook events, one at a time: planning reads the
// chats, and two plans for one chat at once would both start it.
func (s *Server) planLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-s.events:
			s.Plan(ctx, e)
		}
	}
}

// Plan plans an event and queues its runs.
func (s *Server) Plan(ctx context.Context, e event.Event) (plan.Result, error) {
	planner := &plan.Planner{API: s.API(e.Repo), Repo: e.Repo, Bot: s.Bot, Chats: s.Store, Checker: s.Checker, Now: s.now, Log: s.Log}
	result, err := planner.Plan(ctx, e)
	if err != nil {
		s.logf("%s: planning a %s event: %v", e.Repo, e.Kind, err)
	}
	for _, failure := range result.Failures {
		s.logf("%s: %s", e.Repo, failure)
	}
	for _, r := range result.Runs {
		s.queue.Submit(r)
	}
	return result, err
}

// scheduleLoop looks at the repositories' schedules every minute; the first
// look covers the minutes since the last one, up to a week, so tasks missed
// while the gardener was not running run once.
func (s *Server) scheduleLoop(ctx context.Context) {
	for {
		s.tick(ctx)
		now := s.now()
		next := now.Truncate(time.Minute).Add(time.Minute + time.Second)
		select {
		case <-ctx.Done():
			return
		case <-time.After(next.Sub(now)):
		}
	}
}

func (s *Server) tick(ctx context.Context) {
	lastTick, _ := s.state.Last()
	now := s.now()
	for _, repo := range s.Config.Repos {
		if ctx.Err() != nil {
			return
		}
		s.Plan(ctx, event.Scheduled(repo, lastTick))
	}
	s.state.Tick(now.Truncate(time.Minute), now)
	if err := s.state.Save(now); err != nil {
		s.logf("saving the state: %v", err)
	}
}

// catchUp asks GitHub to send again the deliveries that did not reach the
// server since a little before it was last up (it was down, or the tunnel
// was).
func (s *Server) catchUp(ctx context.Context, lastUp time.Time) {
	if s.App == nil || lastUp.IsZero() {
		return
	}
	deliveries, err := s.App.Deliveries(ctx, lastUp.Add(-10*time.Minute))
	if err != nil {
		s.logf("reading the App's deliveries: %v", err)
		return
	}
	done := map[string]bool{}
	for _, delivery := range deliveries {
		if delivery.OK() {
			done[delivery.GUID] = true
		}
	}
	asked := 0
	for _, delivery := range deliveries { // newest first: the latest attempt
		if done[delivery.GUID] || s.state.Seen(delivery.GUID) {
			continue
		}
		done[delivery.GUID] = true
		if err := s.App.Redeliver(ctx, delivery.ID); err != nil {
			s.logf("redelivering %s (%s): %v", delivery.GUID, delivery.Event, err)
			continue
		}
		asked++
	}
	if asked > 0 {
		s.logf("asked GitHub to send %d missed webhook deliveries again", asked)
	}
}

// Queue is the server's queue (tests).
func (s *Server) Queue() *Queue { return s.queue }

// Wait waits for the runs going on (tests).
func (s *Server) Wait() { s.runs.Wait() }

func ensureSocketDirectory(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
