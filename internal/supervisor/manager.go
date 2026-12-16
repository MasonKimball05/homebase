package supervisor

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"

	"github.com/MasonKimball05/homebase/internal/config"
)

// Manager runs every app from the config, and can switch to a new config
// while they run (Apply).
type Manager struct {
	logDir string

	applying sync.Mutex // one Apply at a time

	mu      sync.RWMutex // guards what's below
	apps    []*running   // in config order
	ctx     context.Context
	closing bool
}

// running is an app and the goroutine supervising it.
type running struct {
	*App
	cfg  config.App // as configured; App.cfg is the part it runs by
	stop context.CancelCauseFunc
	done chan struct{} // closed once it has stopped (nil until Manager.Run)
}

var errConfigChanged = errors.New("its settings changed")

func NewManager(cfg config.Config) *Manager {
	m := &Manager{logDir: cfg.LogDir}
	for _, ac := range cfg.Apps {
		m.apps = append(m.apps, &running{App: NewApp(ac, cfg.LogDir), cfg: ac})
	}
	return m
}

// Run supervises all apps until ctx is cancelled, then waits for every app
// to stop, so none are left running without a supervisor.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.ctx = ctx
	for _, r := range m.apps {
		m.start(r)
	}
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	m.closing = true // an Apply still under way must not start anything now
	apps := m.apps
	m.mu.Unlock()
	for _, r := range apps {
		<-r.done
	}
}

// Hold keeps an app that would start by itself waiting, with the reason on
// its card, until something calls Do("start"). Call it before Run. It reports
// whether there was anything to hold.
func (m *Manager) Hold(name, why string) bool {
	a, ok := m.App(name)
	if !ok || !a.cfg.Autostart {
		return false
	}
	a.hold = true
	a.update(func(s *Status) { s.Message = why })
	return true
}

// start runs r's supervisor. Call with m.mu held.
func (m *Manager) start(r *running) {
	ctx, stop := context.WithCancelCause(m.ctx)
	r.stop, r.done = stop, make(chan struct{})
	go func() {
		defer close(r.done)
		r.App.Run(ctx)
	}()
}

// Changes is what Apply did, by app name.
type Changes struct {
	Added     []string `json:"added"`
	Removed   []string `json:"removed"`
	Restarted []string `json:"restarted"`
}

// Apply switches to a new list of apps. Only apps whose own settings changed
// are restarted; the others keep running without noticing. An app you had
// stopped stays stopped.
func (m *Manager) Apply(apps []config.App) (Changes, error) {
	m.applying.Lock()
	defer m.applying.Unlock()

	m.mu.RLock()
	old, live := m.apps, m.ctx != nil && !m.closing
	m.mu.RUnlock()
	if !live {
		return Changes{}, errors.New("homebase is starting or stopping; try again in a moment")
	}

	ch := Changes{Added: []string{}, Removed: []string{}, Restarted: []string{}}
	before := map[string]*running{}
	for _, r := range old {
		before[r.Name()] = r
	}
	next := make([]*running, 0, len(apps))
	fresh := map[*running]bool{}
	for _, ac := range apps {
		was := before[ac.Name]
		delete(before, ac.Name)
		if was != nil && reflect.DeepEqual(runsBy(was.cfg), runsBy(ac)) {
			// Same process; only how it's shown, built or backed up changed.
			was.App.update(func(s *Status) { s.Title, s.URL = ac.Title, ac.URL })
			next = append(next, &running{App: was.App, cfg: ac, stop: was.stop, done: was.done})
			continue
		}
		r := &running{App: NewApp(ac, m.logDir), cfg: ac}
		fresh[r] = true
		next = append(next, r)
		if was == nil {
			ch.Added = append(ch.Added, ac.Name)
			continue
		}
		ch.Restarted = append(ch.Restarted, ac.Name)
		r.App.Logs = was.App.Logs                  // keep its log going
		r.App.hold = was.Status().State == Stopped // (a crashed one gets another go: this may be the fix)
		r.App.resume = !r.App.hold
		was.stop(errConfigChanged)
	}
	for _, r := range old {
		if before[r.Name()] == r {
			ch.Removed = append(ch.Removed, r.Name())
			r.stop(errConfigChanged)
		}
	}
	// Wait for the old copies to be gone: the new ones use the same ports.
	for _, r := range old {
		if before[r.Name()] == r || slices.Contains(ch.Restarted, r.Name()) {
			<-r.done
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing || m.ctx.Err() != nil {
		return ch, errors.New("homebase is shutting down")
	}
	m.apps = next
	for _, r := range next {
		if fresh[r] {
			m.start(r)
		}
	}
	return ch, nil
}

// runsBy is the part of an app's settings its process and health checks
// depend on. The rest can change without a restart.
func runsBy(a config.App) config.App {
	a.Title, a.URL, a.Source, a.Backup, a.StandIn = "", "", nil, nil, nil
	return a
}

func (m *Manager) App(name string) (*App, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, r := range m.apps {
		if r.Name() == name {
			return r.App, true
		}
	}
	return nil, false
}

// Configs returns every app's settings as they are now, in config order.
func (m *Manager) Configs() []config.App {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]config.App, len(m.apps))
	for i, r := range m.apps {
		out[i] = r.cfg
	}
	return out
}

// Statuses returns every app's status in config order.
func (m *Manager) Statuses() []Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Status, len(m.apps))
	for i, r := range m.apps {
		out[i] = r.Status()
	}
	return out
}
