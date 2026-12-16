// Package backup saves each app's data every night: one zip per app, checked
// after it's written, with old ones cleared out and a second copy sent to
// another folder or another machine running homebase.
//
// Backups hold databases and whatever else the config lists, so they're never
// readable over the network: the dashboard shows when they were made, and
// another machine can leave its own here (with the shared token), but there's
// no way to fetch one. Restoring is done on the machine itself (see README).
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/config"
)

const (
	// Something's wrong if there's been no good backup for this long.
	staleAfter = 36 * time.Hour
	// The other machine may well be off for a day: that's not news.
	copyStaleAfter = 3 * 24 * time.Hour
	retryCopies    = 30 * time.Minute
	firstRunDelay  = 2 * time.Minute // after homebase starts, if there's never been one
	maxUpload      = 8 << 30
)

// AppState is what's known about one app's backups. It's kept on disk, so a
// restart doesn't forget a failure.
type AppState struct {
	Since    time.Time `json:"since"` // when this app was first due to be backed up
	LastGood time.Time `json:"last_good"`
	File     string    `json:"file"`
	Bytes    int64     `json:"bytes"`
	Error    string    `json:"error,omitempty"` // of the latest try
	// Copies: where (a folder, or "@machine") -> how that went.
	Copies map[string]CopyState `json:"copies,omitempty"`
}

type CopyState struct {
	File  string    `json:"file"`
	At    time.Time `json:"at"`
	Error string    `json:"error,omitempty"`
}

type state struct {
	LastRun time.Time            `json:"last_run"`
	Apps    map[string]*AppState `json:"apps"`
}

type Service struct {
	cfg     config.Backups
	apps    func() []config.App
	host    string
	peers   map[string]string // name -> URL
	token   string
	logf    func(string, ...any)
	now     func() time.Time
	started time.Time
	client  *http.Client

	work    sync.Mutex // held while backing up
	copying sync.Mutex // held while sending second copies, which can take long

	mu      sync.Mutex // guards st and running
	st      state
	running bool
}

// New prepares the service. token is the one shared with peers ("" if there
// are none to share with).
func New(cfg config.Backups, apps func() []config.App, host string, peers []config.Peer, token string, logf func(string, ...any)) (*Service, error) {
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	s := &Service{cfg: cfg, apps: apps, host: machineName(host), peers: map[string]string{}, token: token, logf: logf,
		now: time.Now, started: time.Now(), client: &http.Client{Timeout: time.Hour}}
	for _, p := range peers {
		s.peers[p.Name] = p.URL
	}
	s.st.Apps = map[string]*AppState{}
	data, err := os.ReadFile(s.statePath())
	if err == nil {
		err = json.Unmarshal(data, &s.st)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		logf("backups: couldn't read %s, starting it afresh: %v", s.statePath(), err)
		s.st = state{}
	}
	if s.st.Apps == nil {
		s.st.Apps = map[string]*AppState{}
	}
	return s, nil
}

func (s *Service) statePath() string { return filepath.Join(s.cfg.Dir, "state.json") }

// machineName makes a hostname safe as a folder name on either end.
func machineName(host string) string {
	host, _, _ = strings.Cut(strings.ToLower(host), ".")
	host = strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, host), "-")
	if host == "" {
		return "machine"
	}
	return host[:min(len(host), 40)]
}

// Run backs up every night until ctx is done.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	copied := s.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.meet()
		if s.due() {
			s.BackUp(ctx)
			copied = s.now()
		} else if s.now().Sub(copied) >= retryCopies {
			s.copyMissing(ctx) // a machine that was off earlier may be on now
			copied = s.now()
		}
	}
}

// meet starts the clock for apps that are new to the list, so that one added
// today isn't reported as having gone without backups since last month.
func (s *Service) meet() {
	s.mu.Lock()
	var fresh []string
	for _, a := range s.toBackUp() {
		if st := s.st.Apps[a.Name]; st == nil || st.Since.IsZero() {
			fresh = append(fresh, a.Name)
		}
	}
	s.mu.Unlock()
	for _, name := range fresh {
		s.change(name, func(st *AppState) { st.Since = s.now() })
	}
}

// due: the last run was before the latest time one should have happened.
// A machine that was off at that time catches up when it's next on.
func (s *Service) due() bool {
	s.mu.Lock()
	last := s.st.LastRun
	s.mu.Unlock()
	now := s.now()
	if last.IsZero() {
		return now.Sub(s.started) >= firstRunDelay
	}
	at, _ := time.Parse("15:04", s.cfg.At) // checked by config.Load
	slot := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, now.Location())
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -1)
	}
	return last.Before(slot)
}

func (s *Service) toBackUp() []config.App {
	return slices.DeleteFunc(s.apps(), func(a config.App) bool { return len(a.Backup) == 0 })
}

// BackUp saves every app that lists something to save. One failing doesn't
// stop the others.
func (s *Service) BackUp(ctx context.Context) {
	s.meet()
	if s.all(ctx) {
		s.copyMissing(ctx)
	}
}

func (s *Service) all(ctx context.Context) bool {
	s.work.Lock()
	defer s.work.Unlock()
	s.setRunning(true)
	defer s.setRunning(false)
	for _, a := range s.toBackUp() {
		if ctx.Err() != nil {
			return false
		}
		_, _ = s.one(ctx, a) // recorded
	}
	s.mu.Lock()
	s.st.LastRun = s.now()
	s.mu.Unlock()
	s.save()
	return true
}

// App backs up one app right now (before an update changes its data) and
// returns the file. Apps with nothing to back up are fine: "".
func (s *Service) App(ctx context.Context, name string) (string, error) {
	s.work.Lock()
	defer s.work.Unlock()
	for _, a := range s.toBackUp() {
		if a.Name == name {
			return s.one(ctx, a)
		}
	}
	return "", nil
}

func (s *Service) one(ctx context.Context, a config.App) (string, error) {
	at := s.now()
	dir := filepath.Join(s.cfg.Dir, a.Name)
	file := fileName(a.Name, at)
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = archive(ctx, a.Backup, filepath.Join(dir, file))
	}
	if err != nil && ctx.Err() != nil {
		return "", ctx.Err() // homebase is stopping, not a failed backup
	}
	s.change(a.Name, func(st *AppState) {
		if err != nil {
			st.Error = err.Error()
			return
		}
		st.LastGood, st.File, st.Error = at, file, ""
		if fi, err := os.Stat(filepath.Join(dir, file)); err == nil {
			st.Bytes = fi.Size()
		}
	})
	if err != nil {
		s.logf("backups: %s failed: %v", a.Name, err)
		return "", err
	}
	s.logf("backups: %s saved as %s", a.Name, file)
	if err := prune(dir, a.Name, s.keep(), at); err != nil {
		s.logf("backups: clearing out old ones: %v", err)
	}
	return filepath.Join(dir, file), nil
}

func (s *Service) keep() time.Duration { return time.Duration(s.cfg.KeepDays) * 24 * time.Hour }

// ---- second copies ----

func (s *Service) targets() []string {
	t := slices.Clone(s.cfg.CopyTo)
	for _, p := range s.cfg.CopyToPeers {
		t = append(t, "@"+p)
	}
	return t
}

// copyMissing brings every target up to date with each app's newest backup.
func (s *Service) copyMissing(ctx context.Context) {
	s.copying.Lock()
	defer s.copying.Unlock()
	for _, a := range s.toBackUp() {
		s.mu.Lock()
		st := s.st.Apps[a.Name]
		var file string
		have := map[string]string{}
		if st != nil {
			file = st.File
			for t, c := range st.Copies {
				have[t] = c.File
			}
		}
		s.mu.Unlock()
		if file == "" {
			continue
		}
		for _, target := range s.targets() {
			if have[target] == file || ctx.Err() != nil {
				continue
			}
			err := s.copyOne(ctx, target, a.Name, file)
			s.change(a.Name, func(st *AppState) {
				if st.Copies == nil {
					st.Copies = map[string]CopyState{}
				}
				c := st.Copies[target]
				if c.Error = ""; err != nil {
					c.Error = err.Error()
				} else {
					c.File, c.At = file, s.now()
				}
				st.Copies[target] = c
			})
			if err != nil {
				s.logf("backups: copying %s to %s: %v (will try again)", file, target, err)
			}
		}
	}
}

func (s *Service) copyOne(ctx context.Context, target, app, file string) error {
	src := filepath.Join(s.cfg.Dir, app, file)
	if peer, ok := strings.CutPrefix(target, "@"); ok {
		return s.send(ctx, s.peers[peer], app, src)
	}
	// Never create the folder: with the drive unplugged that would quietly
	// fill the disk it's supposed to protect.
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		return fmt.Errorf("%s isn't there (is the drive connected?)", target)
	}
	dir := filepath.Join(target, "homebase-"+s.host, app)
	if err := copyInto(src, dir); err != nil {
		return err
	}
	return prune(dir, app, s.keep(), s.now())
}

// send leaves a copy on another machine's homebase (see receive).
func (s *Service) send(ctx context.Context, base, app, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"api/peer/backups/"+app+"/"+filepath.Base(path), io.NopCloser(f))
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-Homebase-Machine", s.host)
	req.Header.Set("X-Homebase-Sha256", hex.EncodeToString(h.Sum(nil)))
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		return fmt.Errorf("it said %s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

// ---- state ----

func (s *Service) change(app string, f func(*AppState)) {
	s.mu.Lock()
	st := s.st.Apps[app]
	if st == nil {
		st = &AppState{}
		s.st.Apps[app] = st
	}
	f(st)
	s.mu.Unlock()
	s.save()
}

func (s *Service) setRunning(on bool) {
	s.mu.Lock()
	s.running = on
	s.mu.Unlock()
}

func (s *Service) save() {
	s.mu.Lock()
	data, _ := json.MarshalIndent(s.st, "", "  ")
	s.mu.Unlock()
	if err := os.WriteFile(s.statePath()+".tmp", data, 0o600); err == nil {
		err = os.Rename(s.statePath()+".tmp", s.statePath())
		if err != nil {
			s.logf("backups: saving state: %v", err)
		}
	}
}

// Problems are what your phone should hear about.
func (s *Service) Problems() []alerts.Problem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []alerts.Problem
	now := s.now()
	for _, a := range s.toBackUp() {
		st := s.st.Apps[a.Name]
		if st == nil {
			continue // new: meet hasn't seen it yet
		}
		since := st.Since
		if !st.LastGood.IsZero() {
			since = st.LastGood
		}
		switch {
		case st.Error != "":
			out = append(out, alerts.Problem{Key: "backup " + a.Name, Title: "Backing up " + a.Title + " failed", Detail: st.Error, Fixed: a.Title + " is backed up again", Priority: "high"})
		case now.Sub(since) > staleAfter && now.Sub(s.started) > time.Hour:
			out = append(out, alerts.Problem{Key: "backup " + a.Name, Title: a.Title + " hasn't been backed up", Detail: "Nothing since " + since.Format("Mon 2 Jan 15:04"), Fixed: a.Title + " is backed up again", Priority: "high"})
		}
		for _, target := range s.targets() {
			c := st.Copies[target]
			last := c.At
			if last.IsZero() {
				last = st.Since
			}
			if c.File != st.File && now.Sub(last) > copyStaleAfter && now.Sub(s.started) > time.Hour {
				where := strings.TrimPrefix(target, "@")
				out = append(out, alerts.Problem{Key: "backup copy " + a.Name + " " + target, Title: fmt.Sprintf("%s's second backup copy is %d days old", a.Title, int(now.Sub(last).Hours()/24)), Detail: "Copying to " + where + ": " + c.Error, Fixed: a.Title + "'s backups reach " + where + " again", Priority: "high"})
			}
		}
	}
	return out
}

// View is what the dashboard shows.
type View struct {
	Running bool                `json:"running"`
	At      string              `json:"at"`
	Apps    map[string]AppState `json:"apps"` // only those with something to back up
}

func (s *Service) View() View {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := View{Running: s.running, At: s.cfg.At, Apps: map[string]AppState{}}
	for _, a := range s.toBackUp() {
		v.Apps[a.Name] = AppState{}
		if st := s.st.Apps[a.Name]; st != nil {
			c := *st
			c.Copies = maps.Clone(st.Copies)
			v.Apps[a.Name] = c
		}
	}
	return v
}
