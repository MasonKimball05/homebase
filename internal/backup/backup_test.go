package backup

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MasonKimball05/homebase/internal/config"
)

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func py(t *testing.T, code string, args ...string) string {
	t.Helper()
	out, err := exec.Command(Python(), append([]string{"-c", code}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

type rig struct {
	*Service
	clock time.Time
	apps  []config.App
}

func newRig(t *testing.T, cfg config.Backups, token string, peers []config.Peer, apps ...config.App) *rig {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = filepath.Join(t.TempDir(), "backups")
	}
	if cfg.At == "" {
		cfg.At = "03:30"
	}
	if cfg.KeepDays == 0 {
		cfg.KeepDays = 14
	}
	r := &rig{clock: time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local), apps: apps}
	s, err := New(cfg, func() []config.App { return slices.Clone(r.apps) }, "Mini.local", peers, token, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return r.clock }
	s.started = r.clock
	r.Service = s
	return r
}

func unzip(t *testing.T, path string) map[string]string {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	out := map[string]string{}
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		r.Close()
		out[f.Name] = string(b)
	}
	return out
}

// The point of it all: a database being written to the whole time comes back
// whole, including what was still in its -wal file.
func TestBacksUpALiveDatabase(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "storage", "production.sqlite3")
	put(t, filepath.Join(dir, "storage", "uploads", "cv.pdf"), "a file")
	// Two rows that must always agree, rewritten as fast as it can.
	writer := exec.Command(Python(), "-c", `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
c.execute("PRAGMA journal_mode=WAL")
c.execute("CREATE TABLE t (id INTEGER PRIMARY KEY, n INTEGER, pad BLOB)")
c.execute("INSERT INTO t VALUES (1, 0, zeroblob(200000)), (2, 0, zeroblob(200000))")
n = 0
while True:
    n += 1
    c.execute("BEGIN")
    c.execute("UPDATE t SET n = ?, pad = randomblob(200000) WHERE id = 1", (n,))
    c.execute("UPDATE t SET n = ?, pad = randomblob(200000) WHERE id = 2", (n,))
    c.execute("COMMIT")
    if n == 5: print("going", flush=True)
`, db)
	out, _ := writer.StdoutPipe()
	if err := writer.Start(); err != nil {
		t.Skip("needs python3:", err)
	}
	defer func() { _ = writer.Process.Kill(); _ = writer.Wait() }()
	if _, err := io.ReadFull(out, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}

	r := newRig(t, config.Backups{}, "", nil, config.App{Name: "gradtrack", Title: "Gradtrack", Backup: []string{filepath.Join(dir, "storage")}})
	for range 5 {
		r.clock = r.clock.Add(time.Minute)
		r.BackUp(t.Context())
		st := r.View().Apps["gradtrack"]
		if st.Error != "" || st.Bytes == 0 {
			t.Fatalf("state: %+v", st)
		}
		files := unzip(t, filepath.Join(r.cfg.Dir, "gradtrack", st.File))
		if files["storage/uploads/cv.pdf"] != "a file" || !strings.Contains(files["RESTORE.txt"], filepath.Join(dir, "storage")) {
			t.Errorf("missing a file or the restore note: %q", files["RESTORE.txt"])
		}
		for name := range files {
			if strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") {
				t.Errorf("%s shouldn't be in there", name)
			}
		}
		restored := filepath.Join(t.TempDir(), "r.db")
		put(t, restored, files["storage/production.sqlite3"])
		got := py(t, `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
a, b = [r[0] for r in c.execute("SELECT n FROM t ORDER BY id")]
print(c.execute("PRAGMA integrity_check").fetchone()[0], a == b and a >= 5)`, restored)
		if got != "ok True" {
			t.Fatalf("restored database: %s", got)
		}
	}
}

func TestFailuresAreKeptAndReported(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "good.txt"), "fine")
	r := newRig(t, config.Backups{}, "", nil,
		config.App{Name: "bad", Title: "Bad", Backup: []string{filepath.Join(dir, "missing.db")}},
		config.App{Name: "good", Title: "Good", Backup: []string{filepath.Join(dir, "good.txt")}},
		config.App{Name: "none", Title: "Nothing to save"})
	r.BackUp(t.Context())
	v := r.View()
	if v.Apps["bad"].Error == "" || v.Apps["good"].Error != "" || v.Apps["good"].File == "" || len(v.Apps) != 2 {
		t.Errorf("view: %+v", v)
	}
	if p := r.Problems(); len(p) != 1 || p[0].Title != "Backing up Bad failed" {
		t.Errorf("problems: %+v", p)
	}
	if left, _ := filepath.Glob(filepath.Join(r.cfg.Dir, "bad", "*")); len(left) != 0 {
		t.Errorf("a failed backup left %v", left)
	}

	// It's remembered across a restart of homebase, and clears once it works.
	again, err := New(r.cfg, r.Service.apps, "mini", nil, "", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Problems()) != 1 {
		t.Error("the failure was forgotten by a restart")
	}
	put(t, filepath.Join(dir, "missing.db"), "here now")
	r.BackUp(t.Context())
	if p := r.Problems(); len(p) != 0 {
		t.Errorf("still reporting %+v", p)
	}
	// Backups quietly not happening is a problem too.
	r.clock = r.clock.Add(staleAfter + time.Hour)
	if p := r.Problems(); len(p) != 2 || !strings.Contains(p[0].Title, "hasn't been backed up") {
		t.Errorf("stale: %+v", p)
	}
}

// Switched on last month; an app added today hasn't missed anything.
func TestNewAppIsntOverdue(t *testing.T) {
	r := newRig(t, config.Backups{}, "", nil)
	r.BackUp(t.Context())
	r.clock = r.clock.AddDate(0, 1, 0)
	r.apps = []config.App{{Name: "new", Title: "New", Backup: []string{"/nowhere/yet"}}}
	if p := r.Problems(); len(p) != 0 {
		t.Errorf("before it's even noticed: %+v", p)
	}
	r.meet()
	if p := r.Problems(); len(p) != 0 {
		t.Errorf("just added: %+v", p)
	}
	r.clock = r.clock.Add(staleAfter + time.Minute)
	if p := r.Problems(); len(p) != 1 {
		t.Errorf("a day and a half later: %+v, want it reported", p)
	}
}

// Sending a copy to a slow machine mustn't hold up an update, which has the
// app stopped while it waits for its own backup.
func TestCopiesDontBlockBackups(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-release
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "x")
	put(t, f, "x")
	r := newRig(t, config.Backups{CopyToPeers: []string{"slow"}}, "token", []config.Peer{{Name: "slow", URL: srv.URL + "/"}}, config.App{Name: "web", Title: "Web", Backup: []string{f}})
	over := make(chan struct{})
	go func() { r.BackUp(t.Context()); close(over) }()
	<-arrived
	if r.View().Running {
		t.Error("still says it's backing up while only a copy is on its way")
	}
	done := make(chan string)
	go func() { file, _ := r.App(t.Context(), "web"); done <- file }()
	select {
	case file := <-done:
		if file == "" {
			t.Error("no backup made")
		}
	case <-time.After(5 * time.Second):
		t.Error("an update's backup waited for the copy")
	}
	close(release)
	<-over
}

func TestDue(t *testing.T) {
	r := newRig(t, config.Backups{At: "03:30"}, "", nil)
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.Local) }
	check := func(what string, want bool) {
		t.Helper()
		if got := r.due(); got != want {
			t.Errorf("%s: due = %v", what, got)
		}
	}
	check("just started, never ran", false)
	r.clock = r.clock.Add(firstRunDelay)
	check("two minutes in, never ran", true)
	r.st.LastRun = at(14, 12, 2)
	r.clock = at(15, 3, 29)
	check("not yet", false)
	r.clock = at(15, 3, 30)
	check("time", true)
	r.st.LastRun = at(15, 3, 30)
	r.clock = at(15, 23, 0)
	check("done for today", false)
	r.clock = at(18, 9, 0)
	check("was off for three nights", true)
}

func TestPrune(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local)
	day := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	keep := []string{fileName("web", day(1)), fileName("web", day(13)), "notes.txt", "web-old.zip", fileName("web-two", day(99)), "web-20260101-000000.zip.bak", fileName("web", day(0)) + ".partial"}
	gone := []string{fileName("web", day(15)), fileName("web", day(200)), fileName("web", day(3)) + ".partial"}
	for _, f := range append(slices.Clone(keep), gone...) {
		put(t, filepath.Join(dir, f), "x")
	}
	if err := prune(dir, "web", 14*24*time.Hour, now); err != nil {
		t.Fatal(err)
	}
	for _, f := range keep {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s should have been left alone", f)
		}
	}
	for _, f := range gone {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s should be gone", f)
		}
	}
	// However old, the last one stays.
	only := t.TempDir()
	put(t, filepath.Join(only, fileName("web", day(400))), "x")
	_ = prune(only, "web", time.Hour, now)
	if e, _ := os.ReadDir(only); len(e) != 1 {
		t.Error("deleted the only backup there was")
	}
}

func TestSecondCopies(t *testing.T) {
	const token = "a-long-shared-token"
	other := newRig(t, config.Backups{AcceptBackups: true}, token, nil)
	mux := http.NewServeMux()
	other.Register(mux, func(*http.Request) bool { return false })
	up := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			http.Error(w, "asleep", http.StatusBadGateway)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	src, drive := t.TempDir(), filepath.Join(t.TempDir(), "usb")
	put(t, filepath.Join(src, "jobs.txt"), "precious")
	r := newRig(t, config.Backups{CopyTo: []string{drive}, CopyToPeers: []string{"pc"}}, token,
		[]config.Peer{{Name: "pc", URL: srv.URL + "/"}},
		config.App{Name: "jobs", Title: "Jobs", Backup: []string{filepath.Join(src, "jobs.txt")}})

	up = false // the PC is off and the drive isn't plugged in
	r.BackUp(t.Context())
	st := r.View().Apps["jobs"]
	if st.Error != "" || st.Copies["@pc"].Error == "" || st.Copies[drive].Error == "" {
		t.Errorf("state: %+v", st)
	}
	if _, err := os.Stat(drive); err == nil {
		t.Error("made a folder where the drive should have been")
	}
	if p := r.Problems(); len(p) != 0 {
		t.Errorf("a PC that's off tonight isn't worth an alert: %+v", p)
	}
	r.started = r.started.Add(-2 * time.Hour)
	r.clock = r.clock.Add(copyStaleAfter + time.Minute)
	r.BackUp(t.Context())
	if p := r.Problems(); len(p) != 2 || !strings.Contains(p[0].Title, "3 days old") {
		t.Errorf("after three days it is: %+v", p)
	}

	up = true
	if err := os.Mkdir(drive, 0o755); err != nil {
		t.Fatal(err)
	}
	r.copyMissing(t.Context())
	st = r.View().Apps["jobs"]
	for _, p := range []string{filepath.Join(drive, "homebase-mini", "jobs", st.File), filepath.Join(other.cfg.Dir, "from-mini", "jobs", st.File)} {
		if got := unzip(t, p)["jobs.txt"]; got != "precious" {
			t.Errorf("%s holds %q", p, got)
		}
	}
	if len(r.Problems()) != 0 || st.Copies["@pc"].Error != "" {
		t.Errorf("not cleared: %+v", st)
	}
}

func TestReceiveRefuses(t *testing.T) {
	r := newRig(t, config.Backups{AcceptBackups: true}, "right-token", nil)
	ok := "/api/peer/backups/web/" + fileName("web", r.clock)
	send := func(svc *rig, path, token, machine, sum string) int {
		mux := http.NewServeMux()
		svc.Register(mux, func(*http.Request) bool { return true })
		req := httptest.NewRequest("PUT", path, bytes.NewReader([]byte("zip")))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Homebase-Machine", machine)
		req.Header.Set("X-Homebase-Sha256", sum)
		req.Header.Set("X-Homebase", "1") // the dashboard's header is no substitute for the token
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	off := newRig(t, config.Backups{}, "right-token", nil)
	noToken := newRig(t, config.Backups{AcceptBackups: true}, "", nil)
	for _, c := range []struct {
		what                      string
		svc                       *rig
		path, token, machine, sum string
		want                      int
	}{
		{"wrong token", r, ok, "wrong", "pc", "", 403},
		{"no token", r, ok, "", "pc", "", 403},
		{"not accepting", off, ok, "right-token", "pc", "", 403},
		{"no token set up here", noToken, ok, "", "pc", "", 403},
		{"another name", r, "/api/peer/backups/web/evil.sh", "right-token", "pc", "", 400},
		{"another app's file", r, "/api/peer/backups/other/" + fileName("web", r.clock), "right-token", "pc", "", 400},
		{"climbing out", r, ok, "right-token", "../../etc", "", 400},
		{"damaged", r, ok, "right-token", "pc", strings.Repeat("0", 64), 500},
		{"good", r, ok, "right-token", "pc", "", 201},
	} {
		if got := send(c.svc, c.path, c.token, c.machine, c.sum); got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
	files, _ := filepath.Glob(filepath.Join(r.cfg.Dir, "from-pc", "*", "*"))
	if len(files) != 1 {
		t.Errorf("stored %v, want only the good one", files)
	}
}
