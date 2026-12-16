// Package deploy updates the hosted apps from git: it checks each app's repo
// for commits the app isn't running yet, and, when asked, does what
// scripts/update.sh does: pull, stop, build, start. If the build fails, the
// repo is put back and the app is started again as it was.
//
// What it runs is only ever the "source" block in the config. The dashboard
// can say which app to update, never what to run.
package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/projects"
	"github.com/MasonKimball05/homebase/internal/quiet"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

const (
	gitTimeout   = 2 * time.Minute
	buildTimeout = 20 * time.Minute
	upTimeout    = 2 * time.Minute // for an app to come up after its update
	maxSubjects  = 8
)

// AppState is one app's updates, for the dashboard.
type AppState struct {
	// Behind is how many commits upstream aren't in what's running.
	Behind    int       `json:"behind"`
	Commits   []string  `json:"commits"` // their subjects, newest first
	CheckedAt time.Time `json:"checked_at"`
	Error     string    `json:"error,omitempty"` // of the latest check
	Step      string    `json:"step,omitempty"`  // while updating: what it's doing
	Last      *Result   `json:"last,omitempty"`  // the latest update since homebase started
}

type Result struct {
	OK      bool      `json:"ok"`
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

type Service struct {
	mgr    *supervisor.Manager
	backup func(ctx context.Context, app string) (file string, err error) // optional: run before a build
	path   string                                                         // deployed.json
	logf   func(string, ...any)
	git    func(ctx context.Context, dir string, args ...string) ([]byte, error)

	work sync.Mutex // one check or update at a time: apps can share a repo

	mu sync.Mutex // guards what's below
	// deployed is the commit each app was last built from. It can't be read
	// from the repo: two apps can share one, and pulling isn't building.
	deployed map[string]string
	apps     map[string]*AppState
}

func New(mgr *supervisor.Manager, statePath string, backup func(context.Context, string) (string, error), logf func(string, ...any)) *Service {
	s := &Service{mgr: mgr, backup: backup, path: statePath, logf: logf, git: projects.RunGitAction, deployed: map[string]string{}, apps: map[string]*AppState{}}
	if data, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(data, &s.deployed); err != nil || s.deployed == nil {
			s.deployed = map[string]string{}
		}
	}
	return s
}

// Run checks for new commits every so often until ctx is done.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	for wait := 20 * time.Second; ; wait = every { // soon after a start, then regularly
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		s.Check(ctx)
	}
}

// Check fetches every repo and works out what each app is missing.
func (s *Service) Check(ctx context.Context) {
	s.work.Lock()
	defer s.work.Unlock()
	fetched := map[string]error{}
	for _, a := range s.mgr.Configs() {
		if a.Source == nil || ctx.Err() != nil {
			continue
		}
		dir := a.Source.RepoDir
		err, done := fetched[dir]
		if !done {
			_, err = s.run(ctx, dir, "fetch", "--quiet")
			fetched[dir] = err
		}
		s.compare(ctx, a, err)
	}
}

func (s *Service) run(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	out, err := s.git(ctx, dir, args...)
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			text = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], reason(text))
	}
	return text, nil
}

// reason picks the line of git's output that says what went wrong; general
// advice often follows it.
func reason(text string) string {
	lines := strings.Split(text, "\n")
	for _, l := range lines {
		if strings.HasPrefix(l, "fatal: ") || strings.HasPrefix(l, "error: ") {
			return l
		}
	}
	return lines[len(lines)-1]
}

// compare records how far an app is behind its upstream branch.
func (s *Service) compare(ctx context.Context, a config.App, fetchErr error) {
	dir := a.Source.RepoDir
	behind, commits := 0, []string{}
	err := fetchErr
	if err == nil {
		s.mu.Lock()
		from := s.deployed[a.Name]
		s.mu.Unlock()
		if from == "" {
			// First sight of this app: take it to be running what's checked out.
			if from, err = s.run(ctx, dir, "rev-parse", "HEAD"); err == nil {
				s.setDeployed(a.Name, from)
			}
		}
		var n, log string
		if err == nil {
			n, err = s.run(ctx, dir, "rev-list", "--count", from+"..@{upstream}")
		}
		if err == nil {
			behind, err = strconv.Atoi(n)
		}
		if err == nil && behind > 0 {
			log, err = s.run(ctx, dir, "log", "--format=%s", "-n", strconv.Itoa(maxSubjects), from+"..@{upstream}")
			commits = strings.Split(log, "\n")
		}
	}
	s.change(a.Name, func(st *AppState) {
		st.CheckedAt, st.Error = time.Now(), ""
		if err != nil {
			st.Error = err.Error() // keep the last known count: being offline isn't news
			return
		}
		st.Behind, st.Commits = behind, commits
	})
}

var (
	errBusy    = errors.New("another app is being checked or updated; try again in a moment")
	errUnknown = errors.New("no such app, or it has no \"source\" in the config")
)

func (s *Service) find(name string) (config.App, error) {
	for _, a := range s.mgr.Configs() {
		if a.Name == name && a.Source != nil {
			return a, nil
		}
	}
	return config.App{}, errUnknown
}

// Start begins updating an app and returns; the dashboard follows along
// through View and the app's log.
func (s *Service) Start(ctx context.Context, name string) error {
	a, err := s.find(name)
	if err != nil {
		return err
	}
	if !s.work.TryLock() {
		return errBusy
	}
	s.step(name, "Starting")
	go func() {
		defer s.work.Unlock()
		msg, err := s.update(ctx, a)
		res := Result{OK: err == nil, At: time.Now(), Message: msg}
		if err != nil {
			res.Message = err.Error()
		}
		s.note(name, "update: %s", res.Message)
		s.logf("update %s: %s", name, res.Message)
		s.compare(ctx, a, nil)
		s.change(name, func(st *AppState) { st.Step, st.Last = "", &res })
	}()
	return nil
}

func (s *Service) update(ctx context.Context, a config.App) (string, error) {
	dir := a.Source.RepoDir
	s.step(a.Name, "Pulling")
	before, err := s.run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	// Some apps run straight from their repo, so for them pulling is already
	// changing what runs. If the update doesn't go through, undo the pull.
	// (--keep refuses rather than lose uncommitted changes.)
	undo := func(why error) error {
		if _, err := s.run(ctx, dir, "reset", "--keep", before); err != nil {
			return fmt.Errorf("%w. Its code couldn't be put back to the version before, either: %v", why, err)
		}
		return fmt.Errorf("%w. It's still on the version before", why)
	}
	if _, err := s.run(ctx, dir, "pull", "--ff-only", "--quiet"); err != nil {
		return "", fmt.Errorf("nothing was changed: %w", err)
	}
	head, err := s.run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}

	app, ok := s.mgr.App(a.Name)
	if !ok {
		return "", errUnknown
	}
	// One you stopped yourself gets the new version but stays stopped.
	st := app.Status()
	wasUp := st.State != supervisor.Stopped
	s.step(a.Name, "Stopping")
	if err := app.Do("stop"); err != nil {
		return "", undo(err)
	}
	if st := s.waitFor(ctx, a.Name, supervisor.Stopped, supervisor.Crashed); st != supervisor.Stopped && st != supervisor.Crashed {
		return "", undo(fmt.Errorf("it wouldn't stop (it's %s)", st))
	}

	// With the app stopped its data holds still, and a build may change it
	// (a Rails app migrates its database).
	var saved string
	if s.backup != nil {
		s.step(a.Name, "Backing up")
		saved, err = s.backup(ctx, a.Name)
	}
	if err != nil {
		err = undo(fmt.Errorf("backing it up first failed: %w", err))
	} else {
		s.step(a.Name, "Building")
		if err = s.build(ctx, a); err != nil {
			err = undo(fmt.Errorf("the build failed (%w)", err))
			if saved != "" {
				// A build can change data before it fails, and git can't undo that.
				err = fmt.Errorf("%w. Its data from just before is in %s", err, saved)
			}
		} else {
			s.setDeployed(a.Name, head)
		}
	}
	if !wasUp {
		return "Updated. It was stopped before, so it still is.", err
	}

	s.step(a.Name, "Starting")
	if app, ok = s.mgr.App(a.Name); ok {
		err = errors.Join(err, app.Do("start"))
	}
	if now := s.waitFor(ctx, a.Name, supervisor.Running, supervisor.Crashed, supervisor.Backoff, supervisor.External); now != supervisor.Running {
		return "", errors.Join(err, fmt.Errorf("it's %s after the update; see its log", now))
	}
	return "Updated and running.", err
}

// build runs source.build in the repo, with its output in the app's log.
func (s *Service) build(ctx context.Context, a config.App) error {
	app, ok := s.mgr.App(a.Name)
	if !ok {
		return errUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	s.note(a.Name, "building: %s", strings.Join(a.Source.Build, " "))
	w, done := app.Logs.Writer("out")
	defer done()
	cmd := exec.CommandContext(ctx, a.Source.Build[0], a.Source.Build[1:]...)
	cmd.Dir = a.Source.RepoDir
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = 10 * time.Second
	quiet.Hide(cmd)
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("it took longer than %s", buildTimeout)
	}
	return err
}

// waitFor returns the app's state once it's one of those, or as it is when
// time runs out.
func (s *Service) waitFor(ctx context.Context, name string, want ...supervisor.State) supervisor.State {
	var now supervisor.State
	for end := time.Now().Add(upTimeout); ; {
		app, ok := s.mgr.App(name)
		if !ok {
			return "gone from the config"
		}
		now = app.Status().State
		for _, w := range want {
			if now == w {
				return now
			}
		}
		if time.Now().After(end) || ctx.Err() != nil {
			return now
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Built records that something else (scripts/update.sh) just built the app
// from what's checked out.
func (s *Service) Built(ctx context.Context, name string) error {
	a, err := s.find(name)
	if err != nil {
		return err
	}
	s.work.Lock()
	defer s.work.Unlock()
	head, err := s.run(ctx, a.Source.RepoDir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	s.setDeployed(name, head)
	s.compare(ctx, a, nil)
	return nil
}

// ---- state ----

func (s *Service) note(name, format string, args ...any) {
	if app, ok := s.mgr.App(name); ok {
		app.Logs.Sysf(format, args...)
	}
}

func (s *Service) change(name string, f func(*AppState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.apps[name] == nil {
		s.apps[name] = &AppState{Commits: []string{}}
	}
	f(s.apps[name])
}

func (s *Service) step(name, what string) { s.change(name, func(st *AppState) { st.Step = what }) }

func (s *Service) setDeployed(name, commit string) {
	s.mu.Lock()
	s.deployed[name] = commit
	data, _ := json.MarshalIndent(s.deployed, "", "  ")
	s.mu.Unlock()
	err := os.WriteFile(s.path+".tmp", data, 0o644)
	if err == nil {
		err = os.Rename(s.path+".tmp", s.path)
	}
	if err != nil {
		s.logf("updates: saving %s: %v", s.path, err)
	}
}

// View is every app with a source block.
func (s *Service) View() map[string]AppState {
	cfgs := s.mgr.Configs()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]AppState{}
	known := maps.Clone(s.apps)
	for _, a := range cfgs {
		if a.Source == nil {
			continue
		}
		out[a.Name] = AppState{Commits: []string{}}
		if st := known[a.Name]; st != nil {
			out[a.Name] = *st
		}
	}
	return out
}

// Register adds:
//
//	POST /api/updates/check         look for new commits now
//	POST /api/updates/{app}/run     update it
//	POST /api/updates/{app}/built   scripts/update.sh just did
//
// What each app is missing (View) is in /api/status.
func (s *Service) Register(mux *http.ServeMux, allowed func(*http.Request) bool) {
	post := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !allowed(r) {
				reply(w, http.StatusForbidden, map[string]string{"error": "request not from the dashboard"})
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("POST /api/updates/check", post(func(w http.ResponseWriter, r *http.Request) {
		s.Check(r.Context())
		reply(w, http.StatusOK, s.View())
	}))
	mux.HandleFunc("POST /api/updates/{app}/{what}", post(func(w http.ResponseWriter, r *http.Request) {
		var err error
		switch r.PathValue("what") {
		case "run":
			err = s.Start(context.WithoutCancel(r.Context()), r.PathValue("app"))
		case "built":
			err = s.Built(r.Context(), r.PathValue("app"))
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			reply(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		reply(w, http.StatusAccepted, s.View())
	}))
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
