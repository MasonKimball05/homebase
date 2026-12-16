package supervisor

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/MasonKimball05/homebase/internal/config"
)

// helperConfig is an app that just runs (see TestMain).
func helperConfig(t *testing.T, name string) config.App {
	t.Helper()
	cfg := helperApp(t, "sleep", "", nil).cfg
	cfg.Name, cfg.Title = name, name
	return cfg
}

func pids(m *Manager) map[string]int {
	out := map[string]int{}
	for _, s := range m.Statuses() {
		out[s.Name] = s.PID
	}
	return out
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestApplyOnlyTouchesWhatChanged(t *testing.T) {
	a, b, c, gone := helperConfig(t, "a"), helperConfig(t, "b"), helperConfig(t, "c"), helperConfig(t, "gone")
	m := NewManager(config.Config{LogDir: t.TempDir(), Apps: []config.App{a, b, c, gone}})
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan struct{})
	go func() { m.Run(ctx); close(over) }()
	waitUntil(t, "all four", func() bool { p := pids(m); return p["a"] > 0 && p["b"] > 0 && p["c"] > 0 && p["gone"] > 0 })
	before := pids(m)

	// You stopped c yourself.
	appC, _ := m.App("c")
	_ = appC.Do("stop")
	waitUntil(t, "c to stop", func() bool { return appC.Status().State == Stopped })
	goneApp, _ := m.App("gone")

	// a: only its title and build change. b and c: their command lines. d: new.
	a.Title, a.Source, a.Backup = "Renamed", &config.Source{RepoDir: "/x", Build: []string{"true"}}, []string{"/data"}
	b.Env = map[string]string{"HOMEBASE_HELPER": "sleep", "EXTRA": "1"}
	c.Env = map[string]string{"HOMEBASE_HELPER": "sleep", "EXTRA": "1"}
	d := helperConfig(t, "d")
	ch, err := m.Apply([]config.App{d, a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ch.Added, []string{"d"}) || !slices.Equal(ch.Removed, []string{"gone"}) || !slices.Equal(ch.Restarted, []string{"b", "c"}) {
		t.Errorf("changes = %+v", ch)
	}
	waitUntil(t, "b and d", func() bool { p := pids(m); return p["b"] > 0 && p["d"] > 0 })
	after := pids(m)
	if after["a"] != before["a"] {
		t.Errorf("a was restarted (pid %d -> %d), though only its title and build changed", before["a"], after["a"])
	}
	if after["b"] == before["b"] {
		t.Error("b should be a new process")
	}
	if after["c"] != 0 {
		t.Error("c was stopped by hand; new settings shouldn't start it")
	}
	if _, ok := after["gone"]; ok || goneApp.Status().PID != 0 {
		t.Error("gone should be stopped and off the list")
	}
	sts := m.Statuses()
	if sts[0].Name != "d" || sts[1].Title != "Renamed" {
		t.Errorf("order or title not updated: %q, %q", sts[0].Name, sts[1].Title)
	}
	if bApp, _ := m.App("b"); bApp.Status().Restarts != 0 {
		t.Error("a settings change isn't a crash")
	}

	// The same again changes nothing.
	ch, err = m.Apply([]config.App{d, a, b, c})
	if err != nil || len(ch.Added)+len(ch.Removed)+len(ch.Restarted) != 0 {
		t.Errorf("applying the same config did something: %+v, %v", ch, err)
	}

	cancel()
	<-over
	for name, pid := range pids(m) {
		if pid != 0 {
			t.Errorf("%s still running after shutdown", name)
		}
	}
	if _, err := m.Apply(nil); err == nil {
		t.Error("Apply after shutdown should refuse")
	}
	if _, err := os.Stat(m.logDir + "/b.log"); err != nil {
		t.Error(err)
	}
}

func TestHistory(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var h history
	if h.values(at) != nil {
		t.Error("no checks yet: no values")
	}
	h.add(at, Health{OK: true, LatencyMs: 10})
	h.add(at.Add(time.Minute), Health{OK: true, LatencyMs: 30})
	h.add(at.Add(2*time.Minute), Health{OK: false, LatencyMs: 5000}) // a timeout isn't a response time
	h.add(at.Add(6*time.Minute), Health{OK: false})                  // down for this whole stretch
	// Nothing at all from :10 to :15, then back.
	h.add(at.Add(16*time.Minute), Health{OK: true, LatencyMs: 8})
	if got, want := h.values(at.Add(17*time.Minute)), []int64{20, -1, -1, 8}; !slices.Equal(got, want) {
		t.Errorf("values = %v, want %v", got, want)
	}
	for i := range 400 {
		h.add(at.Add(time.Duration(i)*slotLength), Health{OK: true, LatencyMs: 1})
	}
	if n := len(h.values(at.Add(399 * slotLength))); n != historySlots {
		t.Errorf("kept %d stretches, want %d", n, historySlots)
	}
}

// An app that's running though it doesn't start by itself (it's standing in
// for another machine) must come back when its settings change.
func TestApplyKeepsRunningWithoutAutostart(t *testing.T) {
	a := helperConfig(t, "a")
	a.Autostart = false
	m := NewManager(config.Config{LogDir: t.TempDir(), Apps: []config.App{a}})
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan struct{})
	go func() { m.Run(ctx); close(over) }()
	defer func() { cancel(); <-over }()
	app, _ := m.App("a")
	_ = app.Do("start")
	waitUntil(t, "a", func() bool { return pids(m)["a"] > 0 })
	was := pids(m)["a"]
	a.Env = map[string]string{"HOMEBASE_HELPER": "sleep", "EXTRA": "1"}
	if _, err := m.Apply([]config.App{a}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "a again", func() bool { p := pids(m)["a"]; return p > 0 && p != was })
}

func TestStopAndWaitOutlastsAQueuedStart(t *testing.T) {
	a := helperConfig(t, "a")
	a.Autostart = false
	m := NewManager(config.Config{LogDir: t.TempDir(), Apps: []config.App{a}})
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan struct{})
	go func() { m.Run(ctx); close(over) }()
	defer func() { cancel(); <-over }()
	app, _ := m.App("a")
	for range 5 {
		_ = app.Do("start")
		if err := app.StopAndWait(10 * time.Second); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if pids(m)["a"] != 0 {
			t.Fatal("it started after it was stopped")
		}
	}
}
