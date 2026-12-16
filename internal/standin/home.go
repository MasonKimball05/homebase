package standin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

// Home is the side that owns the apps. It gives the one machine named in an
// app's "stand_in" copies of its data, and takes the data back afterwards,
// but only if its own hasn't changed since the copy the stand-in started from.
type Home struct {
	mgr   *supervisor.Manager
	token string
	dir   string // what was replaced or refused is kept here
	keep  int
	logf  func(string, ...any)
	now   func() time.Time

	work     sync.Mutex           // one copy or return at a time
	returned map[string]returned  // app -> what was last taken back
	copies   map[string]knownCopy // app -> its version when last looked at

	mu        sync.Mutex
	held      map[string]*waiting // apps not started yet
	undecided map[string]string   // app -> who changed it too: both versions are kept until you choose
}

type waiting struct {
	until time.Time
	heard bool // the stand-in says it's bringing the data
}

// returned is remembered because the stand-in may not hear that its data
// arrived, and send it (or a later version) again.
type returned struct {
	Handover string `json:"handover"`
	Version  string `json:"version"`
}

// knownCopy saves copying everything again just to see that nothing changed.
type knownCopy struct {
	info  Info
	files string // names, sizes and times
	at    time.Time
}

const (
	aliveEvery = 15 * time.Second
	// After this machine was gone (off, or asleep) long enough for another to
	// stand in, its apps wait for it: first to be heard from, then to return
	// the data. Nobody stands in before 3 minutes, so 2 is on the safe side.
	goneLong     = 2 * time.Minute
	waitToHear   = 2 * time.Minute
	waitToReturn = 10 * time.Minute
)

func NewHome(mgr *supervisor.Manager, token, dir string, logf func(string, ...any)) (*Home, error) {
	h := &Home{mgr: mgr, token: token, dir: dir, keep: 10, logf: logf, now: wallClock, returned: map[string]returned{}, copies: map[string]knownCopy{}, held: map[string]*waiting{}, undecided: map[string]string{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if data, err := os.ReadFile(h.statePath()); err == nil {
		_ = json.Unmarshal(data, &h.returned)
	}
	return h, nil
}

// wallClock leaves out Go's other clock, which stops while a machine sleeps.
func wallClock() time.Time { return time.Now().Round(0) }

func (h *Home) statePath() string { return filepath.Join(h.dir, "returned.json") }
func (h *Home) alivePath() string { return filepath.Join(h.dir, "alive") }

func (h *Home) mine() []config.App {
	var out []config.App
	for _, a := range h.mgr.Configs() {
		if a.StandIn != nil && a.StandIn.By != "" {
			out = append(out, a)
		}
	}
	return out
}

// Prepare comes before any app starts. It undoes a swap that was cut off, and
// if this machine was gone long enough for another to have taken over, its
// apps wait a little: one that writes as it starts would clash with the data
// that's about to come back.
func (h *Home) Prepare() error {
	var gone time.Duration
	if st, err := os.Stat(h.alivePath()); err == nil {
		gone = h.now().Sub(st.ModTime())
	}
	for _, a := range h.mine() {
		if err := repair(a.StandIn.Data); err != nil {
			return fmt.Errorf("stand-in: putting %s's data back: %w", a.Name, err)
		}
		if gone >= goneLong && h.mgr.Hold(a.Name, waitingFor(a)) {
			h.held[a.Name] = &waiting{until: h.now().Add(waitToHear)}
		}
	}
	return nil
}

func waitingFor(a config.App) string {
	return "Waiting a moment for " + a.StandIn.By + ", in case it has newer data."
}

// woke: this machine slept long enough for another to have taken over, and
// its apps just carried on. They wait too, as after a restart.
func (h *Home) woke() {
	for _, a := range h.mine() {
		app, ok := h.mgr.App(a.Name)
		if !ok || app.Status().PID == 0 {
			continue
		}
		h.mu.Lock()
		h.held[a.Name] = &waiting{until: h.now().Add(waitToHear)}
		h.mu.Unlock()
		if err := app.StopAndWait(stopLimit); err != nil {
			h.logf("stand-in: %s: %v", a.Name, err)
			continue
		}
		app.SetMessage(waitingFor(a))
	}
}

// Run notes that this machine is up, and starts the apps nobody came back for.
func (h *Home) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var noted time.Time
	last := h.now()
	for {
		if h.now().Sub(last) >= goneLong {
			h.woke()
		}
		last = h.now()
		if h.now().Sub(noted) >= aliveEvery {
			noted = h.now()
			if err := os.WriteFile(h.alivePath(), nil, 0o600); err != nil {
				h.logf("stand-in: %v", err)
			}
			_ = os.Chtimes(h.alivePath(), noted, noted) // writing nothing may not count as a change
		}
		h.mu.Lock()
		for app, w := range h.held {
			if h.now().After(w.until) {
				h.logf("stand-in: starting %s without hearing more", app)
				h.letGo(app)
			}
		}
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// letGo starts an app that was waiting. Call with h.mu held.
func (h *Home) letGo(app string) {
	if _, ok := h.held[app]; !ok {
		return
	}
	delete(h.held, app)
	if a, ok := h.mgr.App(app); ok {
		_ = a.Do("start")
	}
}

// heard: the stand-in asked for the list, and said what it's running.
func (h *Home) heard(who string, standing, undecided []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.mine() {
		if a.StandIn.By != who {
			continue
		}
		if slices.Contains(undecided, a.Name) {
			h.undecided[a.Name] = who
		} else {
			delete(h.undecided, a.Name)
		}
		switch w := h.held[a.Name]; {
		case w == nil:
		case !slices.Contains(standing, a.Name):
			h.letGo(a.Name)
		case !w.heard: // (once, or a return that keeps failing would keep it down for good)
			w.heard, w.until = true, h.now().Add(waitToReturn)
		}
	}
}

// Problems: this machine may be the only one that can reach your phone.
func (h *Home) Problems() []alerts.Problem {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []alerts.Problem
	for _, a := range h.mine() {
		if who, ok := h.undecided[a.Name]; ok {
			out = append(out, alerts.Problem{Key: "standin undecided " + a.Name, Title: a.Title + " changed in two places", Detail: "It changed here and on " + who + ". Choose which to keep on " + who + "'s dashboard.", Fixed: a.Title + " is settled", Priority: "high"})
		}
	}
	return out
}

// Register adds, for the machine named in "by" and only with the token:
//
//	GET /api/peer/standin         each app's data version
//	GET /api/peer/standin/{app}   a copy of its data
//	PUT /api/peer/standin/{app}   the data comes back
func (h *Home) Register(mux *http.ServeMux, _ func(*http.Request) bool) {
	mux.HandleFunc("GET /api/peer/standin", h.only(func(w http.ResponseWriter, r *http.Request, who string) {
		standing := strings.Split(r.Header.Get("X-Homebase-Standing"), ",")
		h.heard(who, standing, strings.Split(r.Header.Get("X-Homebase-Undecided"), ","))
		out := map[string]offer{}
		h.work.Lock()
		defer h.work.Unlock()
		for _, a := range h.mine() {
			if a.StandIn.By != who || slices.Contains(standing, a.Name) {
				continue
			}
			info, err := h.version(r.Context(), a)
			if err != nil {
				h.logf("stand-in: copying %s: %v", a.Name, err)
				out[a.Name] = offer{Error: err.Error()}
				continue
			}
			out[a.Name] = offer{Info: info}
		}
		reply(w, http.StatusOK, out)
	}))
	mux.HandleFunc("GET /api/peer/standin/{app}", h.only(func(w http.ResponseWriter, r *http.Request, who string) {
		a, ok := h.find(r.PathValue("app"), who)
		if !ok {
			reply(w, http.StatusNotFound, refusal{Why: "no such app for you"})
			return
		}
		h.work.Lock()
		tmp, info, err := h.copyOf(r.Context(), a)
		h.work.Unlock()
		if err != nil {
			reply(w, http.StatusInternalServerError, refusal{Why: err.Error()})
			return
		}
		defer os.Remove(tmp)
		w.Header().Set("X-Homebase-Version", info.Version)
		w.Header().Set("Content-Type", "application/zip")
		http.ServeFile(w, r, tmp)
	}))
	mux.HandleFunc("PUT /api/peer/standin/{app}", h.only(h.takeBack))
}

type offer struct {
	Info
	Error string `json:"error,omitempty"`
}

// refusal is why something wasn't done. Conflict: both sides changed, so
// somebody has to choose.
type refusal struct {
	Why      string `json:"error"`
	Conflict bool   `json:"conflict,omitempty"`
}

func (r *refusal) Error() string { return r.Why }

func (h *Home) only(f func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		who := r.Header.Get("X-Homebase-Machine")
		if h.token == "" || who == "" || subtle.ConstantTimeCompare([]byte(given), []byte(h.token)) != 1 {
			reply(w, http.StatusForbidden, refusal{Why: "wrong PEER_TOKEN"})
			return
		}
		f(w, r, who)
	}
}

func (h *Home) find(name, who string) (config.App, bool) {
	for _, a := range h.mine() {
		if a.Name == name && a.StandIn.By == who {
			return a, true
		}
	}
	return config.App{}, false
}

// copyOf packs the app's data as it is now into a file the caller removes.
func (h *Home) copyOf(ctx context.Context, a config.App) (string, Info, error) {
	tmp := filepath.Join(h.dir, fmt.Sprintf("%s-%d.tmp", a.Name, h.now().UnixNano()))
	info, err := pack(ctx, a.StandIn.Data, tmp)
	return tmp, info, err
}

// version says which data the app has now. It only makes a copy to find out if
// a file looks different, or it's been a while (Windows can be slow to update
// a file's time while it's open).
func (h *Home) version(ctx context.Context, a config.App) (Info, error) {
	files := describe(a.StandIn.Data)
	if k, ok := h.copies[a.Name]; ok && k.files == files && h.now().Sub(k.at) < 5*time.Minute {
		return k.info, nil
	}
	tmp, info, err := h.copyOf(ctx, a)
	if err != nil {
		return Info{}, err
	}
	os.Remove(tmp)
	h.copies[a.Name] = knownCopy{info, files, h.now()}
	return info, nil
}

func (h *Home) takeBack(w http.ResponseWriter, r *http.Request, who string) {
	a, ok := h.find(r.PathValue("app"), who)
	if !ok {
		reply(w, http.StatusNotFound, refusal{Why: "no such app for you"})
		return
	}
	// First the whole file, checked, with the app still running.
	got := filepath.Join(h.dir, fmt.Sprintf("%s-%s-from-%s.zip", a.Name, h.now().Format("20060102-150405"), who))
	if err := receive(got, http.MaxBytesReader(w, r.Body, 8<<30), r.Header.Get("X-Homebase-Sha256")); err != nil {
		reply(w, http.StatusBadRequest, refusal{Why: err.Error()})
		return
	}
	info, err := inspect(r.Context(), got, len(a.StandIn.Data))
	if err != nil {
		os.Remove(got)
		reply(w, http.StatusBadRequest, refusal{Why: "that copy can't be used: " + err.Error()})
		return
	}
	// From here on it's finished even if the other side hangs up.
	ctx := context.WithoutCancel(r.Context())
	h.work.Lock()
	defer h.work.Unlock()
	from := handover{
		id: r.Header.Get("X-Homebase-Handover"), base: r.Header.Get("X-Homebase-Base"),
		force: r.Header.Get("X-Homebase-Force") == "1", info: info, file: got,
	}
	code, no := h.swap(ctx, a, from)
	if no != nil {
		h.logf("stand-in: not taking %s back from %s: %s", a.Name, who, no.Why)
		if !no.Conflict {
			os.Remove(got) // it'll be sent again
		}
		reply(w, code, no)
		return
	}
	h.returned[a.Name] = returned{from.id, info.Version}
	data, _ := json.Marshal(h.returned)
	if err := os.WriteFile(h.statePath(), data, 0o600); err != nil {
		h.logf("stand-in: %v", err)
	}
	h.logf("stand-in: %s's data is back from %s", a.Name, who)
	reply(w, http.StatusOK, info)
}

// handover is what the stand-in sent.
type handover struct {
	id    string // one per time it stood in
	base  string // the version it started from
	force bool   // you chose this one
	info  Info
	file  string
}

// swap stops the app, makes sure nothing here would be lost, puts the data in
// place and starts the app again (whatever happens, if it was running).
func (h *Home) swap(ctx context.Context, a config.App, from handover) (int, *refusal) {
	app, ok := h.mgr.App(a.Name)
	if !ok {
		return http.StatusNotFound, &refusal{Why: "no such app"}
	}
	last := h.returned[a.Name]
	if last == (returned{from.id, from.info.Version}) {
		return 0, nil // it didn't hear our answer the first time
	}
	wasUp, retry := app.Status().State != supervisor.Stopped, false
	failed := func(why string) (int, *refusal) {
		retry = true
		return http.StatusInternalServerError, &refusal{Why: why}
	}
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch _, held := h.held[a.Name]; {
		case held && retry: // it'll be sent again: keep waiting
			app.SetMessage(waitingFor(a))
		case held:
			h.letGo(a.Name)
		case wasUp:
			_ = app.Do("start")
		}
	}()
	if err := app.StopAndWait(stopLimit); err != nil {
		return failed(err.Error())
	}
	before := filepath.Join(h.dir, fmt.Sprintf("%s-%s-before.zip", a.Name, h.now().Format("20060102-150405")))
	ours, err := pack(ctx, a.StandIn.Data, before)
	if err != nil {
		return failed("its data here couldn't be saved first: " + err.Error())
	}
	ourBase := ours.Version == from.base || last.Handover == from.id && ours.Version == last.Version
	switch {
	case ours.Version == from.info.Version:
		os.Remove(before)
		return 0, nil // the same already
	case from.force:
	case ours.Schema != from.info.Schema:
		return http.StatusConflict, &refusal{Conflict: true, Why: "the two machines run different versions of the app (their databases have different tables)"}
	case !ourBase:
		return http.StatusConflict, &refusal{Conflict: true, Why: "its data changed on both machines"}
	}
	if err := replace(from.file, a.StandIn.Data); err != nil {
		os.Remove(before)
		return failed("putting the data in place: " + err.Error())
	}
	delete(h.copies, a.Name)
	app.Logs.Sysf("took back the data from the machine standing in; what was here is in %s", before)
	tidy(h.dir, a.Name, h.keep)
	return 0, nil
}

const stopLimit = 2 * time.Minute

// receive writes r to dst if it all arrives and matches its checksum.
func receive(dst string, r io.Reader, sum string) error {
	tmp := dst + ".partial"
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, hash), r)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return errors.New("it arrived damaged (wrong checksum)")
	}
	return os.Rename(tmp, dst)
}

// tidy keeps the newest few kept copies of an app's data. (Names sort by time.)
func tidy(dir, app string, keep int) {
	files, _ := filepath.Glob(filepath.Join(dir, app+"-2[0-9][0-9][0-9][0-9][0-9][0-9][0-9]-*.zip"))
	for i := 0; i < len(files)-keep; i++ {
		_ = os.Remove(files[i])
	}
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
