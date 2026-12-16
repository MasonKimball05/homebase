package standin

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/backup"
	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

// The test binary is also the hosted app: with STANDIN_APP set it opens the
// database and stays up. "writer" also adds a row as it starts.
func TestMain(m *testing.M) {
	if db := os.Getenv("STANDIN_APP"); db != "" {
		if os.Getenv("STANDIN_WRITER") != "" {
			if out, err := exec.Command(backup.Python(), "-c", insertPy, db, "written at startup").CombinedOutput(); err != nil {
				log.Fatalf("%v %s", err, out)
			}
		}
		time.Sleep(time.Hour)
	}
	os.Exit(m.Run())
}

const insertPy = `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.execute("PRAGMA journal_mode=WAL")
c.execute("CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY, text TEXT)")
c.execute("INSERT INTO notes (text) VALUES (?)", [sys.argv[2]])
c.commit()`

func py(t *testing.T, code string, args ...string) string {
	t.Helper()
	out, err := exec.Command(backup.Python(), append([]string{"-c", code}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// machine is one homebase with one app, whose data is notes.db and files/.
type machine struct {
	t    *testing.T
	dir  string
	mgr  *supervisor.Manager
	stop func()
}

func (m machine) db() string { return filepath.Join(m.dir, "notes.db") }
func (m machine) add(text string) {
	m.t.Helper()
	py(m.t, insertPy, m.db(), text)
}
func (m machine) notes() string {
	m.t.Helper()
	return py(m.t, `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
assert c.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
print(",".join(r[0] for r in c.execute("SELECT text FROM notes ORDER BY id")))`, m.db())
}
func (m machine) app() *supervisor.App { a, _ := m.mgr.App("notes"); return a }
func (m machine) up() bool             { return m.app().Status().PID > 0 }

func newMachine(t *testing.T, dir string, si config.StandIn, env map[string]string) machine {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	si.Data = []string{filepath.Join(dir, "notes.db"), filepath.Join(dir, "files")}
	si.AfterMin = 10
	e := map[string]string{"STANDIN_APP": si.Data[0]}
	for k, v := range env {
		e[k] = v
	}
	return machine{t: t, dir: dir, mgr: supervisor.NewManager(config.Config{LogDir: t.TempDir(), Apps: []config.App{{
		Name: "notes", Title: "Notes", Dir: dir, Command: exe, Env: e, Autostart: si.By != "", Restart: config.RestartNever, StandIn: &si,
	}}})}
}

func (m *machine) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.mgr.Run(ctx); close(done) }()
	m.stop = func() { cancel(); <-done }
	m.t.Cleanup(m.stop)
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// pair is a desktop that owns Notes and a laptop that stands in for it.
type pair struct {
	t       *testing.T
	pc, mac machine
	home    *Home
	guest   *Guest
	off     atomic.Bool                                     // the desktop doesn't answer
	online  bool                                            // the laptop's own connection
	between atomic.Pointer[func(http.Handler) http.Handler] // a bad connection
	mux     atomic.Pointer[http.ServeMux]
	pcDir   string
	pcEnv   map[string]string
	ticks   int
	clock   time.Time
}

func (p *pair) logf(f string, a ...any) { p.t.Logf(f, a...) }
func (p *pair) now() time.Time          { return p.clock }

const token = "a-token-of-more-than-twenty"

func newPair(t *testing.T, pcEnv map[string]string) *pair {
	p := &pair{t: t, online: true, pcDir: t.TempDir(), pcEnv: pcEnv, clock: time.Now()}
	p.pc.t, p.pc.dir = t, p.pcDir
	p.pc.add("from the desktop")
	write(t, filepath.Join(p.pcDir, "files", "a.txt"), "one")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.off.Load() {
			panic(http.ErrAbortHandler)
		}
		var h http.Handler = p.mux.Load()
		if f := p.between.Load(); f != nil {
			h = (*f)(h)
		}
		h.ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(discard{}, "", 0)
	t.Cleanup(srv.Close)
	p.bootPC()

	p.mac = newMachine(t, t.TempDir(), config.StandIn{For: "pc"}, nil)
	g, err := NewGuest(p.mac.mgr, "mac", token, []config.Peer{{Name: "pc", URL: srv.URL + "/"}}, t.TempDir(), p.logf)
	if err != nil {
		t.Fatal(err)
	}
	g.now = p.now
	g.online = func(context.Context) (bool, error) { return p.online, nil }
	p.guest = g
	if err := g.Prepare(); err != nil {
		t.Fatal(err)
	}
	p.mac.run()
	return p
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

// bootPC starts the desktop's homebase, as after a reboot.
func (p *pair) bootPC() {
	p.t.Helper()
	p.pc = newMachine(p.t, p.pcDir, config.StandIn{By: "mac"}, p.pcEnv)
	h, err := NewHome(p.pc.mgr, token, filepath.Join(p.pcDir, "standin"), p.logf)
	if err != nil {
		p.t.Fatal(err)
	}
	h.now = p.now
	if err := h.Prepare(); err != nil {
		p.t.Fatal(err)
	}
	p.home = h
	p.pc.run()
	mux := http.NewServeMux()
	h.Register(mux, nil)
	p.mux.Store(mux)
	p.off.Store(false)
}

func (p *pair) pcOff() {
	p.off.Store(true)
	p.pc.stop()
	if err := os.WriteFile(p.home.alivePath(), nil, 0o600); err != nil {
		p.t.Fatal(err)
	}
	_ = os.Chtimes(p.home.alivePath(), p.clock, p.clock)
}

// tick lets n of the laptop's looks go by.
func (p *pair) tick(n int) {
	for range n {
		p.clock = p.clock.Add(tickEvery)
		p.guest.Tick(p.t.Context())
	}
}

func (p *pair) state() AppState { return p.guest.state("notes") }

// standIn gets a copy over, then takes the desktop away until the laptop has taken over.
func (p *pair) standIn() {
	p.t.Helper()
	wait(p.t, "the desktop's app", p.pc.up)
	p.tick(1)
	if p.state().Copy == nil {
		p.t.Fatalf("no copy: %+v", p.state())
	}
	p.pcOff()
	p.tick(19)
	if p.state().standing() {
		p.t.Fatal("took over before 10 minutes")
	}
	p.tick(1)
	if !p.state().standing() {
		p.t.Fatalf("didn't take over: %+v", p.state())
	}
	wait(p.t, "the app on the laptop", p.mac.up)
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func TestThereAndBack(t *testing.T) {
	// The desktop's app writes as it starts. It must wait for its data, or
	// that alone would count as a clash.
	p := newPair(t, map[string]string{"STANDIN_WRITER": "1"})
	wait(t, "the startup note", func() bool { return strings.Contains(p.pc.notes(), "startup") })
	p.standIn()
	same(t, "the laptop's notes", p.mac.notes(), "from the desktop,written at startup")
	same(t, "the laptop's file", read(t, filepath.Join(p.mac.dir, "files", "a.txt")), "one")

	p.mac.add("from the laptop")
	write(t, filepath.Join(p.mac.dir, "files", "new", "b.txt"), "two")
	if err := os.Remove(filepath.Join(p.mac.dir, "files", "a.txt")); err != nil {
		t.Fatal(err)
	}

	p.bootPC()
	p.tick(1)
	if p.pc.up() {
		t.Fatal("the desktop's app didn't wait for its data")
	}
	p.tick(1)
	wait(t, "the desktop's app", p.pc.up)
	if p.mac.up() || p.state().standing() || p.state().Conflict != "" {
		t.Fatalf("the laptop didn't let go: %+v", p.state())
	}
	wait(t, "the desktop's second startup", func() bool { return strings.Count(p.pc.notes(), "startup") == 2 })
	same(t, "the desktop's notes", p.pc.notes(), "from the desktop,written at startup,from the laptop,written at startup")
	same(t, "the new file", read(t, filepath.Join(p.pcDir, "files", "new", "b.txt")), "two")
	if exists(filepath.Join(p.pcDir, "files", "a.txt")) {
		t.Error("a file deleted on the laptop came back")
	}
	if left, _ := filepath.Glob(filepath.Join(p.pcDir, "*.homebase-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	if saved, _ := filepath.Glob(filepath.Join(p.pcDir, "standin", "notes-*-before.zip")); len(saved) != 1 {
		t.Errorf("the desktop's old data wasn't kept: %v", saved)
	}

	// And again: the next time starts from what was handed back, plus what
	// the desktop did since.
	p.standIn()
	same(t, "second time", p.mac.notes(), p.pc.notes())
}

func TestNothingChangedHere(t *testing.T) {
	p := newPair(t, nil)
	p.standIn()
	p.bootPC()
	p.tick(2)
	if p.state().standing() || p.mac.up() {
		t.Fatal("still standing in")
	}
	p.tick(1) // now the desktop hears there's nothing to wait for
	wait(t, "the desktop's app", p.pc.up)
	same(t, "notes", p.pc.notes(), "from the desktop")
}

func TestBothChanged(t *testing.T) {
	for _, keep := range []string{"home", "here"} {
		t.Run(keep, func(t *testing.T) {
			p := newPair(t, nil)
			wait(t, "the desktop's app", p.pc.up)
			p.tick(1)
			p.pc.add("after the last copy") // and then it goes off
			p.pcOff()
			p.tick(20)
			p.mac.add("from the laptop")
			p.bootPC()
			p.tick(2)
			st := p.state()
			if st.Conflict == "" || st.standing() || p.mac.up() {
				t.Fatalf("no clash noticed: %+v", st)
			}
			wait(t, "the desktop's app", p.pc.up)
			same(t, "the desktop's notes", p.pc.notes(), "from the desktop,after the last copy")
			p.tick(3)
			for who, ps := range map[string][]alerts.Problem{"laptop": p.guest.Problems(), "desktop": p.home.Problems()} {
				if len(ps) != 1 || !strings.Contains(ps[0].Title, "two places") {
					t.Errorf("no alert from the %s: %+v", who, ps)
				}
			}
			if p.mac.app().Status().Attention == "" {
				t.Error("the laptop's status doesn't say so")
			}
			if p.state().Conflict == "" {
				t.Fatal("the clash went away by itself")
			}

			if err := p.guest.Choose(t.Context(), "notes", keep); err != nil {
				t.Fatal(err)
			}
			want := "from the desktop,after the last copy"
			if keep == "here" {
				want = "from the desktop,from the laptop"
			}
			same(t, "after choosing", p.pc.notes(), want)
			if p.state().Conflict != "" {
				t.Error("still a clash")
			}
			// The one not chosen is still on disk, on both.
			if z, _ := filepath.Glob(filepath.Join(p.guest.dir, "notes-*-returning.zip")); len(z) != 1 {
				t.Errorf("the laptop's version wasn't kept: %v", z)
			}
			p.tick(1)
			if st := p.state(); st.Copy == nil || st.Error != "" {
				t.Errorf("copying didn't resume: %+v", st)
			}
			if ps := append(p.guest.Problems(), p.home.Problems()...); len(ps) > 0 || p.mac.app().Status().Attention != "" {
				t.Errorf("still alerting: %+v", ps)
			}
		})
	}
}

func TestDifferentTables(t *testing.T) {
	p := newPair(t, nil)
	p.standIn()
	py(t, `import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); c.execute("ALTER TABLE notes ADD COLUMN extra"); c.commit()`, p.mac.db())
	p.bootPC()
	p.tick(2)
	if !strings.Contains(p.state().Conflict, "different versions") {
		t.Fatalf("a newer app's database went back unasked: %+v", p.state())
	}
	same(t, "notes", p.pc.notes(), "from the desktop")
}

func TestStaysPutWhenItsOwnConnectionIsGone(t *testing.T) {
	p := newPair(t, nil)
	wait(t, "the desktop's app", p.pc.up)
	p.tick(1)
	p.off.Store(true) // it's only the laptop that can't reach it
	p.online = false
	p.tick(100)
	if p.state().standing() || p.mac.up() {
		t.Fatal("stood in though it was this machine that was offline")
	}
	p.online = true
	p.tick(1)
	if p.state().standing() {
		t.Fatal("time offline counted")
	}
}

// The laptop was asleep when the desktop went off, so nobody knows what
// happened on the desktop after the last copy.
func TestAsksBeforeUsingAnOldCopy(t *testing.T) {
	p := newPair(t, nil)
	wait(t, "the desktop's app", p.pc.up)
	p.tick(1)
	p.clock = p.clock.Add(time.Hour)
	p.pc.add("while the laptop slept")
	p.pcOff()
	p.tick(40)
	if st := p.state(); st.standing() || p.mac.up() || !st.Old {
		t.Fatalf("started from an old copy unasked: %+v", st)
	}
	if ps := p.guest.Problems(); len(ps) != 1 {
		t.Errorf("no alert: %+v", ps)
	}
	if err := p.guest.Use(t.Context(), "notes"); err != nil {
		t.Fatal(err)
	}
	wait(t, "the app on the laptop", p.mac.up)
	// Only looked at: nothing to hand back, so nothing to choose.
	p.bootPC()
	p.tick(3)
	if st := p.state(); st.standing() || st.Conflict != "" || st.Old {
		t.Fatalf("%+v", st)
	}
	wait(t, "the desktop's app", p.pc.up)
	same(t, "notes", p.pc.notes(), "from the desktop,while the laptop slept")
	if err := p.guest.Use(t.Context(), "notes"); err == nil {
		t.Error("it can be started while the desktop has it")
	}
}

// Asleep halfway through the 10 minutes: the desktop may have been back since.
func TestSleepRestartsTheCount(t *testing.T) {
	p := newPair(t, nil)
	wait(t, "the desktop's app", p.pc.up)
	p.tick(1)
	p.pcOff()
	p.tick(15)
	p.clock = p.clock.Add(8 * time.Hour)
	p.tick(40)
	if st := p.state(); st.standing() || !st.Old {
		t.Fatalf("%+v", st)
	}
}

// The desktop sleeps instead of shutting down: its app is still running when
// it wakes, with the old data.
func TestDesktopWakesUp(t *testing.T) {
	p := newPair(t, nil)
	wait(t, "the desktop's app", p.pc.up)
	p.tick(1)
	p.off.Store(true)
	p.tick(20)
	p.mac.add("from the laptop")
	p.off.Store(false)
	p.home.woke()
	if s := p.pc.app().Status(); s.PID != 0 || s.Message == "" {
		t.Fatalf("it's still running on the old data: %+v", s)
	}
	p.tick(2)
	wait(t, "the desktop's app", p.pc.up)
	same(t, "notes", p.pc.notes(), "from the desktop,from the laptop")
}

// Same rows, different file: an app that takes a lock in a table each time it
// starts, or another version of SQLite.
func TestVersionIsAboutTheRows(t *testing.T) {
	dir := t.TempDir()
	m := machine{t: t, dir: dir}
	m.add("one")
	m.add("two")
	version := func() Info {
		info, err := pack(t.Context(), []string{m.db()}, filepath.Join(dir, "x.zip"))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	before, was := version(), read(t, m.db())
	py(t, `import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); c.execute("INSERT INTO notes (text) VALUES ('x')"); c.commit(); c.execute("DELETE FROM notes WHERE text='x'"); c.commit(); c.execute("VACUUM")`, m.db())
	if read(t, m.db()) == was {
		t.Fatal("the file didn't change, so this proves nothing")
	}
	if now := version(); now != before {
		t.Error("the same rows count as a change")
	}
	py(t, `import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); c.execute("UPDATE notes SET text='2' WHERE id=2"); c.commit()`, m.db())
	if now := version(); now.Version == before.Version || now.Schema != before.Schema {
		t.Error("a changed row wasn't noticed")
	}
	py(t, `import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); c.execute("CREATE INDEX i ON notes (text)"); c.commit()`, m.db())
	if version().Schema == before.Schema {
		t.Error("a changed table wasn't noticed")
	}
}

func TestNoCopyYet(t *testing.T) {
	p := newPair(t, nil)
	p.off.Store(true)
	p.tick(30)
	if p.state().standing() || p.mac.up() || !strings.Contains(p.state().Error, "no copy") {
		t.Fatalf("%+v", p.state())
	}
	if err := p.guest.MayStart("notes"); err == nil {
		t.Error("it can be started by hand, with no data")
	}
}

// The connection drops at the worst times while the data goes back.
func TestReturnCutOff(t *testing.T) {
	cut := map[string]func(http.Handler) http.Handler{
		"on the way there": func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					r.Body = http.MaxBytesReader(nil, r.Body, 100)
				}
				next.ServeHTTP(w, r)
			})
		},
		"before the answer": func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					next.ServeHTTP(httptest.NewRecorder(), r)
					panic(http.ErrAbortHandler)
				}
				next.ServeHTTP(w, r)
			})
		},
	}
	for name, f := range cut {
		t.Run(name, func(t *testing.T) {
			p := newPair(t, nil)
			p.standIn()
			p.mac.add("first")
			p.bootPC()
			p.between.Store(&f)
			p.tick(3)
			if st := p.state(); !st.standing() || !st.Paused || p.mac.up() {
				t.Fatalf("should be holding on to the data, stopped: %+v", st)
			}
			if name == "on the way there" && p.pc.up() {
				t.Fatal("the desktop started without the data it was waiting for")
			}
			// One missed check isn't gone; a few are, and the laptop carries on.
			p.pcOff()
			p.tick(leftAgain - 1)
			if p.mac.up() {
				t.Fatal("restarted too soon")
			}
			p.tick(1)
			wait(t, "the app on the laptop", p.mac.up)
			p.mac.add("second")
			p.between.Store(nil)
			p.bootPC()
			p.tick(2)
			if st := p.state(); st.standing() || st.Conflict != "" {
				t.Fatalf("%+v", st)
			}
			wait(t, "the desktop's app", p.pc.up)
			same(t, "notes", p.pc.notes(), "from the desktop,first,second")
		})
	}
}

// An answer that got lost, after which the desktop went on being used.
func TestLostAnswerThenMoreWorkAtHome(t *testing.T) {
	p := newPair(t, nil)
	p.standIn()
	p.mac.add("first")
	p.bootPC()
	lose := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				next.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
			next.ServeHTTP(w, r)
		})
	}
	p.between.Store(&lose)
	p.tick(2)
	wait(t, "the desktop's app", p.pc.up)
	p.pc.add("then at the desktop")
	p.between.Store(nil)
	p.tick(1)
	if st := p.state(); st.standing() || st.Conflict != "" {
		t.Fatalf("%+v", st)
	}
	same(t, "notes", p.pc.notes(), "from the desktop,first,then at the desktop")
}

func TestHomebaseRestartsWhileStandingIn(t *testing.T) {
	p := newPair(t, nil)
	p.standIn()
	p.mac.add("from the laptop")
	p.mac.stop()

	dir, urls := p.guest.dir, p.guest.urls
	p.mac = newMachine(t, p.mac.dir, config.StandIn{For: "pc"}, nil)
	g, err := NewGuest(p.mac.mgr, "mac", token, []config.Peer{{Name: "pc", URL: urls["pc"]}}, dir, p.logf)
	if err != nil {
		t.Fatal(err)
	}
	g.now, g.online, p.guest = p.now, p.guest.online, g
	if err := g.Prepare(); err != nil {
		t.Fatal(err)
	}
	p.mac.run()
	g.resume()
	wait(t, "the app on the laptop", p.mac.up)
	p.bootPC()
	p.tick(2)
	same(t, "notes", p.pc.notes(), "from the desktop,from the laptop")
}

func TestHomeDoesntWaitForever(t *testing.T) {
	p := newPair(t, nil)
	wait(t, "the desktop's app", p.pc.up)
	p.pcOff()
	p.bootPC() // a quick restart
	wait(t, "no waiting after a quick restart", p.pc.up)

	p.pcOff()
	p.clock = p.clock.Add(time.Hour)
	p.bootPC()
	if msg := p.pc.app().Status().Message; !strings.Contains(msg, "mac") {
		t.Errorf("it doesn't say why it's waiting: %q", msg)
	}
	p.clock = p.clock.Add(waitToHear + time.Second) // the laptop is asleep
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go p.home.Run(ctx)
	wait(t, "the desktop's app", p.pc.up)
}

func TestWhoMayAsk(t *testing.T) {
	p := newPair(t, nil)
	ask := func(method, path, tok, who string) int {
		r := httptest.NewRequest(method, path, strings.NewReader("x"))
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Homebase-Machine", who)
		r.Header.Set("X-Homebase", "1") // the dashboard's header is no help
		w := httptest.NewRecorder()
		p.mux.Load().ServeHTTP(w, r)
		return w.Code
	}
	for _, m := range []string{"GET", "PUT"} {
		if c := ask(m, "/api/peer/standin/notes", "wrong", "mac"); c != http.StatusForbidden {
			t.Errorf("%s with a wrong token: %d", m, c)
		}
		if c := ask(m, "/api/peer/standin/notes", token, "someone-else"); c != http.StatusNotFound {
			t.Errorf("%s from another machine: %d", m, c)
		}
	}
	if c := ask("PUT", "/api/peer/standin/notes", token, "mac"); c != http.StatusBadRequest {
		t.Errorf("rubbish was accepted: %d", c)
	}
	same(t, "notes", p.pc.notes(), "from the desktop")
}

func TestCheckRefusesOddNames(t *testing.T) {
	for _, names := range [][]string{{"../x"}, {"0/../../x"}, {"2"}, {"00"}, {"/0"}, {"0/a", "0"}, {"0", "0"}, {`0/..\x`}, {"0/C:x"}, {"-1"}} {
		p := filepath.Join(t.TempDir(), "x.zip")
		f, _ := os.Create(p)
		zw := zip.NewWriter(f)
		for _, n := range names {
			if _, err := zw.Create(n); err != nil {
				t.Fatal(err)
			}
		}
		_ = zw.Close()
		_ = f.Close()
		if _, err := inspect(t.Context(), p, 2); err == nil {
			t.Errorf("%q was accepted", names)
		}
	}
}

// The power goes at every possible moment of a swap.
func TestRepair(t *testing.T) {
	for at := 0; ; at++ {
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
		for _, p := range []string{a, a + "-wal", filepath.Join(b, "x")} {
			write(t, p, "old")
		}
		// The same steps as replace, stopping after `at` of them.
		steps := []func(){
			func() { write(t, a+incoming, "new"); write(t, filepath.Join(b+incoming, "y"), "new") },
			func() { _ = os.Rename(a+"-wal", a+"-wal"+outgoing) },
			func() { _ = os.Rename(a, a+outgoing) },
			func() { _ = os.Rename(a+incoming, a) },
			func() { _ = os.Rename(b, b+outgoing) },
			func() { _ = os.Rename(b+incoming, b) },
			func() { write(t, a+swapped, "") },
			func() { _ = os.Remove(a + outgoing) }, // repair itself cut off
		}
		if at > len(steps) {
			return
		}
		for _, f := range steps[:at] {
			f()
		}
		if err := repair([]string{a, b}); err != nil {
			t.Fatal(err)
		}
		want := "old old old"
		if at >= 7 {
			want = "new gone new"
		}
		side := "gone"
		if exists(a + "-wal") {
			side = read(t, a+"-wal")
		}
		in := "old"
		if exists(filepath.Join(b, "y")) {
			in = "new"
		}
		same(t, fmt.Sprintf("cut off after step %d", at), read(t, a)+" "+side+" "+in, want)
		if left, _ := filepath.Glob(filepath.Join(dir, "*.homebase-*")); len(left) > 0 {
			t.Errorf("step %d: left behind %v", at, left)
		}
	}
}
