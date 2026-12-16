package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

// As in internal/supervisor, the test binary doubles as the hosted app: it
// serves whatever is in the file $SERVE_FILE held when it started.
func TestMain(m *testing.M) {
	if f := os.Getenv("SERVE_FILE"); f != "" {
		body, err := os.ReadFile(f)
		if err != nil {
			os.Exit(1)
		}
		_ = http.ListenAndServe(os.Getenv("SERVE_ADDR"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

type rig struct {
	t       *testing.T
	s       *Service
	mgr     *supervisor.Manager
	work    string // where commits are made
	repo    string // the host's clone
	built   string // what the build writes and the app serves
	addr    string
	backups []string
	failing error
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("its build commands are Unix ones")
	}
	root := t.TempDir()
	r := &rig{t: t, work: filepath.Join(root, "work"), repo: filepath.Join(root, "repo"), built: filepath.Join(root, "built.txt")}
	bare := filepath.Join(root, "github.git")
	git(t, root, "init", "-q", "--bare", "-b", "main", bare)
	git(t, root, "clone", "-q", bare, r.work)
	git(t, r.work, "checkout", "-q", "-B", "main")
	r.commit("v1", "first")
	git(t, root, "clone", "-q", "-b", "main", bare, r.repo)
	if err := os.WriteFile(r.built, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = ln.Addr().String()
	ln.Close()
	self, _ := os.Executable()
	src := &config.Source{RepoDir: r.repo, Build: []string{"sh", "-c", "echo compiling; grep -q broken version.txt && { echo oh no >&2; exit 1; }; cp version.txt " + r.built}}
	web := config.App{Name: "web", Title: "Web", Dir: root, Command: self, Env: map[string]string{"SERVE_FILE": r.built, "SERVE_ADDR": r.addr},
		Health: "http://" + r.addr + "/", Autostart: true, Restart: config.RestartOnFailure, StopTimeoutSec: 5, HealthIntervalSec: 1, Source: src}
	// A second app from the same repo.
	bot := config.App{Name: "bot", Title: "Bot", Dir: root, Command: "true", StopTimeoutSec: 5, HealthIntervalSec: 1,
		Source: &config.Source{RepoDir: r.repo, Build: []string{"true"}}}
	r.mgr = supervisor.NewManager(config.Config{LogDir: filepath.Join(root, "logs"), Apps: []config.App{web, bot}})
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { r.mgr.Run(ctx); close(over) }()
	t.Cleanup(func() { cancel(); <-over })
	r.s = New(r.mgr, filepath.Join(root, "deployed.json"), func(_ context.Context, app string) (string, error) {
		a, _ := r.mgr.App(app)
		r.backups = append(r.backups, fmt.Sprintf("%s while %s", app, a.Status().State))
		return "/backups/" + app + ".zip", r.failing
	}, t.Logf)
	r.s.waitFor(t.Context(), "web", supervisor.Running)
	return r
}

func (r *rig) commit(version, subject string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.work, "version.txt"), []byte(version), 0o644); err != nil {
		r.t.Fatal(err)
	}
	git(r.t, r.work, "add", "-A")
	git(r.t, r.work, "commit", "-q", "-m", subject)
	git(r.t, r.work, "push", "-q", "origin", "main")
}

func (r *rig) serving() string {
	res, err := http.Get("http://" + r.addr)
	if err != nil {
		return "down"
	}
	defer res.Body.Close()
	b := make([]byte, 100)
	n, _ := res.Body.Read(b)
	return string(b[:n])
}

func (r *rig) update(name string) AppState {
	r.t.Helper()
	if err := r.s.Start(r.t.Context(), name); err != nil {
		r.t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if st := r.s.View()[name]; st.Step == "" {
			return st
		}
	}
	r.t.Fatal("the update never finished")
	return AppState{}
}

func TestUpdate(t *testing.T) {
	r := newRig(t)
	r.s.Check(t.Context())
	if st := r.s.View()["web"]; st.Behind != 0 || st.Error != "" {
		t.Fatalf("up to date, but: %+v", st)
	}
	r.commit("v2", "second")
	r.commit("v2b", "third")
	r.s.Check(t.Context())
	if st := r.s.View()["web"]; st.Behind != 2 || strings.Join(st.Commits, ",") != "third,second" {
		t.Fatalf("behind: %+v", st)
	}

	st := r.update("web")
	if !st.Last.OK || st.Behind != 0 || r.serving() != "v2b" {
		t.Fatalf("after updating: %+v, %+v, serving %s", st, st.Last, r.serving())
	}
	if len(r.backups) != 1 || r.backups[0] != "web while stopped" {
		t.Errorf("backups: %v (want one, with the app stopped)", r.backups)
	}
	// The repo they share is pulled, but the bot hasn't been built from it.
	r.s.Check(t.Context())
	if st := r.s.View()["bot"]; st.Behind != 2 {
		t.Errorf("bot: %+v, want it still 2 behind", st)
	}
	// Which homebase remembers after a restart.
	again := New(r.mgr, r.s.path, nil, t.Logf)
	again.Check(t.Context())
	if v := again.View(); v["bot"].Behind != 2 || v["web"].Behind != 0 {
		t.Errorf("after a restart: %+v", v)
	}
	if bot := r.update("bot"); !bot.Last.OK || !strings.Contains(bot.Last.Message, "still is") {
		t.Errorf("bot, which was stopped: %+v", bot.Last)
	}
	if app, _ := r.mgr.App("bot"); app.Status().State != supervisor.Stopped {
		t.Error("updating a stopped app started it")
	}
}

func TestUpdateThatFails(t *testing.T) {
	r := newRig(t)
	r.s.Check(t.Context())
	r.commit("broken", "oops")

	st := r.update("web")
	if st.Last.OK || !strings.Contains(st.Last.Message, "build failed") || !strings.Contains(st.Last.Message, "/backups/web.zip") || st.Behind != 1 || r.serving() != "v1" {
		t.Errorf("broken build: %+v, %+v, serving %s", st, st.Last, r.serving())
	}
	// An app that runs straight from its repo must get its old code back too.
	if b, _ := os.ReadFile(filepath.Join(r.repo, "version.txt")); string(b) != "v1" {
		t.Errorf("the repo was left on %q", b)
	}
	app, _ := r.mgr.App("web")
	var log []string
	for _, l := range app.Logs.Since(0) {
		log = append(log, l.Text)
	}
	if !strings.Contains(strings.Join(log, "\n"), "compiling\noh no") {
		t.Errorf("the build's output isn't in the app's log: %q", log)
	}

	r.commit("v3", "fixed")
	r.failing = errors.New("disk full")
	st = r.update("web")
	if st.Last.OK || !strings.Contains(st.Last.Message, "disk full") || r.serving() != "v1" {
		t.Errorf("failed backup: %+v, serving %s", st.Last, r.serving())
	}
	r.failing = nil
	if st = r.update("web"); !st.Last.OK || r.serving() != "v3" {
		t.Errorf("then fixed: %+v, serving %s", st.Last, r.serving())
	}

	// The host's copy has gone its own way: refuse, and leave the app alone.
	git(t, r.repo, "commit", "-q", "--allow-empty", "-m", "made on the host")
	r.commit("v4", "fourth")
	before := app.Status().PID
	if st = r.update("web"); st.Last.OK || !strings.Contains(st.Last.Message, "nothing was changed") || app.Status().PID != before {
		t.Errorf("diverged: %+v (pid %d -> %d)", st.Last, before, app.Status().PID)
	}
}

// Not being able to look isn't the same as being up to date.
func TestCheckThatFails(t *testing.T) {
	r := newRig(t)
	r.commit("v2", "second")
	r.s.Check(t.Context())
	git(t, r.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	r.s.Check(t.Context())
	if st := r.s.View()["web"]; !strings.Contains(st.Error, "gone.git") || st.Behind != 1 {
		t.Errorf("%+v, want the error, and the last count kept", st)
	}
}

func TestAPI(t *testing.T) {
	r := newRig(t)
	ok := false
	mux := http.NewServeMux()
	r.s.Register(mux, func(*http.Request) bool { return ok })
	post := func(path string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", path, nil))
		return rec.Code
	}
	if c := post("/api/updates/web/run"); c != 403 {
		t.Errorf("from elsewhere: %d", c)
	}
	ok = true
	if c := post("/api/updates/nope/run"); c != 409 {
		t.Errorf("unknown app: %d", c)
	}
	r.s.work.Lock()
	if c := post("/api/updates/web/run"); c != 409 {
		t.Errorf("while busy: %d", c)
	}
	r.s.work.Unlock()
	// update.sh pulled and built on its own, and says so.
	r.s.Check(t.Context())
	r.commit("v2", "second")
	git(t, r.repo, "pull", "-q")
	r.s.Check(t.Context())
	if n := r.s.View()["web"].Behind; n != 1 {
		t.Errorf("pulled but not built: %d behind, want 1", n)
	}
	if c := post("/api/updates/web/built"); c != 202 || r.s.View()["web"].Behind != 0 {
		t.Errorf("built: %d, %+v", c, r.s.View()["web"])
	}
}
