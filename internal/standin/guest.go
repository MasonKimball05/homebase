// Package standin keeps an app available while its home machine is away.
//
// While the home answers, the machine standing in fetches a copy of the
// app's data whenever it changes. When the home has been gone long enough, it
// runs the app itself from the latest copy. When the home is back, it stops
// the app and hands the data back.
//
// Only one side writes at a time, and nothing is ever merged: the home takes
// the data back only if its own hasn't changed since the copy the stand-in
// started from. If both changed, both are kept and you choose.
//
// "Doesn't answer" isn't "is off": if this machine is the one that lost its
// connection, the home may be serving your phone quite happily. So time only
// counts while Tailscale says this machine is online.
package standin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"crypto/sha256"

	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/quiet"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

const (
	tickEvery = 30 * time.Second
	backAfter = 2 // checks in a row the home must answer before handing back
	copyStale = 24 * time.Hour
	// The copy must have been up to date this shortly before the home went.
	// If not (this machine was asleep, say), it may lack your latest changes.
	freshEnough = 3 * time.Minute
	leftAgain   = 4 // checks in a row the home must miss to have left again, mid-return
)

// AppState is one app this machine stands in for. It's kept on disk.
type AppState struct {
	For string `json:"for"`
	// Copy is the latest one fetched, kept as <app>.zip.
	Copy   *Info     `json:"copy,omitempty"`
	CopyAt time.Time `json:"copy_at,omitzero"`
	// Standing in: since when, and the version it started from.
	Since time.Time `json:"since,omitzero"`
	Base  *Info     `json:"base,omitempty"`
	// Paused: stopped here because the home is back, but the data couldn't be
	// handed over yet. Two copies in use at once is how data gets lost.
	Paused bool `json:"paused,omitempty"`
	// Conflict: both sides changed. Ours is kept in Kept until you choose.
	Conflict string `json:"conflict,omitempty"`
	Kept     string `json:"kept,omitempty"`
	// Old: it could stand in now, but the copy may be out of date. You decide.
	Old   bool   `json:"old,omitempty"`
	Error string `json:"error,omitempty"` // what's stopping it from working right now
}

func (s AppState) standing() bool { return s.Base != nil }

type home struct {
	missed, answered int       // checks in a row
	left             time.Time // when the first of the missed ones was
	looked           time.Time
}

type Guest struct {
	mgr    *supervisor.Manager
	me     string
	token  string
	urls   map[string]string // peer name -> dashboard address
	dir    string
	logf   func(string, ...any)
	now    func() time.Time
	client *http.Client
	online func(context.Context) (bool, error) // is this machine connected?

	work sync.Mutex // one step at a time
	wake chan struct{}

	homes map[string]*home // used by Tick only

	mu   sync.Mutex // guards apps
	apps map[string]*AppState
}

func NewGuest(mgr *supervisor.Manager, me, token string, peers []config.Peer, dir string, logf func(string, ...any)) (*Guest, error) {
	g := &Guest{mgr: mgr, me: me, token: token, urls: map[string]string{}, dir: dir, logf: logf, now: wallClock,
		client: &http.Client{Timeout: 10 * time.Minute}, online: tailscaleOnline, wake: make(chan struct{}, 1),
		apps: map[string]*AppState{}, homes: map[string]*home{}}
	for _, p := range peers {
		g.urls[p.Name] = p.URL
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(g.statePath())
	if err == nil {
		err = json.Unmarshal(data, &g.apps)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// It says which apps are standing in. Guessing could lose data.
		return nil, fmt.Errorf("stand-in: can't read %s: %w", g.statePath(), err)
	}
	return g, nil
}

func (g *Guest) statePath() string          { return filepath.Join(g.dir, "state.json") }
func (g *Guest) copyPath(app string) string { return filepath.Join(g.dir, app+".zip") }

func (g *Guest) mine() []config.App {
	var out []config.App
	for _, a := range g.mgr.Configs() {
		if a.StandIn != nil && a.StandIn.For != "" {
			out = append(out, a)
		}
	}
	return out
}

// Prepare comes before any app starts: it undoes a swap that was cut off.
func (g *Guest) Prepare() error {
	for _, a := range g.mine() {
		if err := repair(a.StandIn.Data); err != nil {
			return fmt.Errorf("stand-in: putting %s's data back: %w", a.Name, err)
		}
		g.show(a.Name)
	}
	return nil
}

// show marks the app on the dashboard as here for now, or only on call.
func (g *Guest) show(name string) {
	if app, ok := g.mgr.App(name); ok {
		st, attention := g.state(name), ""
		switch {
		case st.Conflict != "":
			attention = "Changed in two places"
		case st.Paused && st.Error != "":
			attention = "Hasn't gone back to " + st.For + " yet"
		}
		app.SetStandby(!st.standing(), attention)
	}
}

func (g *Guest) Run(ctx context.Context) {
	g.resume()
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	for {
		g.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-g.wake:
		}
	}
}

// resume: homebase restarted while standing in, so carry on where it was.
func (g *Guest) resume() {
	for _, a := range g.mine() {
		if st := g.state(a.Name); st.standing() && !st.Paused {
			if app, ok := g.mgr.App(a.Name); ok {
				g.logf("stand-in: still standing in for %s with %s", a.StandIn.For, a.Name)
				_ = app.Do("start")
			}
		}
	}
}

// Tick looks at each home once and does whatever follows from it.
func (g *Guest) Tick(ctx context.Context) {
	g.work.Lock()
	defer g.work.Unlock()
	byHome := map[string][]config.App{}
	for _, a := range g.mine() {
		byHome[a.StandIn.For] = append(byHome[a.StandIn.For], a)
		g.change(a.Name, func(s *AppState) { s.For = a.StandIn.For })
	}
	for name, apps := range byHome {
		if ctx.Err() != nil {
			return
		}
		h := g.homes[name]
		if h == nil {
			h = &home{}
			g.homes[name] = h
		}
		if g.now().Sub(h.looked) > freshEnough {
			h.missed = 0 // this machine was asleep: who knows what happened meanwhile
		}
		h.looked = g.now()
		if g.answers(ctx, name) {
			h.missed = 0
			h.answered++
			g.present(ctx, name, h, apps)
		} else if ctx.Err() == nil {
			h.answered = 0
			g.absent(ctx, name, h, apps)
		}
		for _, a := range apps {
			g.show(a.Name)
		}
	}
}

// answers: any reply at all means the home's homebase is up.
func (g *Guest) answers(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.urls[name]+"api/status", nil)
	if err != nil {
		return false
	}
	res, err := g.client.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return true
}

func (g *Guest) present(ctx context.Context, name string, h *home, apps []config.App) {
	// Ask first, saying what's running here, so the home knows what to wait for.
	var standing, undecided []string
	for _, a := range apps {
		switch st := g.state(a.Name); {
		case st.standing():
			standing = append(standing, a.Name)
		case st.Conflict != "":
			undecided = append(undecided, a.Name)
		}
	}
	var offers map[string]offer
	head := http.Header{"X-Homebase-Standing": {strings.Join(standing, ",")}, "X-Homebase-Undecided": {strings.Join(undecided, ",")}}
	asked := g.call(ctx, http.MethodGet, name, "", nil, head, func(res *http.Response) error {
		return json.NewDecoder(res.Body).Decode(&offers)
	})
	for _, a := range apps {
		st := g.state(a.Name)
		if st.standing() {
			if h.answered >= backAfter {
				g.handBack(ctx, a)
			}
			continue
		}
		if st.Conflict != "" {
			continue
		}
		err := asked
		if o, ok := offers[a.Name]; err == nil {
			switch {
			case !ok:
				err = fmt.Errorf("%s doesn't offer it (its stand_in there must say by: %q)", name, g.me)
			case o.Error != "":
				err = errors.New(o.Error)
			case st.Copy != nil && st.Copy.Version == o.Version:
				g.change(a.Name, func(s *AppState) { s.CopyAt, s.Error, s.Old = g.now(), "", false })
			default:
				err = g.fetch(ctx, a)
			}
		}
		if err != nil {
			why := "Couldn't copy its data: " + err.Error()
			if why != st.Error {
				g.logf("stand-in: copying %s: %v", a.Name, err)
			}
			g.change(a.Name, func(s *AppState) { s.Error = why })
		}
	}
}

func (g *Guest) fetch(ctx context.Context, a config.App) error {
	tmp := g.copyPath(a.Name) + ".new"
	defer os.Remove(tmp)
	err := g.call(ctx, http.MethodGet, a.StandIn.For, a.Name, nil, nil, func(res *http.Response) error {
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, res.Body)
		return errors.Join(err, f.Sync(), f.Close())
	})
	if err != nil {
		return err
	}
	info, err := inspect(ctx, tmp, len(a.StandIn.Data)) // reads all of it back
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, g.copyPath(a.Name)); err != nil {
		return err
	}
	g.change(a.Name, func(s *AppState) { s.Copy, s.CopyAt, s.Error, s.Old = &info, g.now(), "", false })
	return nil
}

func (g *Guest) absent(ctx context.Context, name string, h *home, apps []config.App) {
	on, err := g.online(ctx)
	if err != nil || !on {
		h.missed = 0
		why := "this machine isn't connected to Tailscale"
		if err != nil {
			why = "it can't tell whether this machine is connected: " + err.Error()
		}
		for _, a := range apps {
			if st := g.state(a.Name); !st.standing() && st.Conflict == "" {
				g.change(a.Name, func(s *AppState) { s.Error = "Not standing in, because " + why })
			}
		}
		return
	}
	if h.missed++; h.missed == 1 {
		h.left = g.now()
	}
	for _, a := range apps {
		st := g.state(a.Name)
		if st.Paused { // the home came back, but left before it took the data
			if h.missed < leftAgain {
				continue
			}
			if app, ok := g.mgr.App(a.Name); ok && app.Do("start") == nil {
				g.change(a.Name, func(s *AppState) { s.Paused, s.Error = false, "" })
			}
			continue
		}
		if st.standing() || st.Conflict != "" || time.Duration(h.missed)*tickEvery < time.Duration(a.StandIn.AfterMin)*time.Minute {
			continue
		}
		if st.Copy == nil {
			g.change(a.Name, func(s *AppState) { s.Error = name + " is away, and there's no copy of its data here yet" })
			continue
		}
		if h.left.Sub(st.CopyAt) > freshEnough {
			// Never old data unasked. You may still want it: see Use.
			g.change(a.Name, func(s *AppState) {
				s.Old, s.Error = true, name+" is away, and this machine wasn't watching when it left, so its copy may lack the latest changes"
			})
			continue
		}
		g.tryTakeOver(ctx, a, *st.Copy)
	}
}

func (g *Guest) tryTakeOver(ctx context.Context, a config.App, c Info) {
	if err := g.takeOver(ctx, a, c); err != nil {
		g.logf("stand-in: couldn't take over %s: %v", a.Name, err)
		g.change(a.Name, func(s *AppState) { s.Error = "Couldn't take over: " + err.Error() })
	}
}

// Use starts an app from a copy that may be old, because you said so.
func (g *Guest) Use(ctx context.Context, name string) error {
	g.work.Lock()
	defer g.work.Unlock()
	for _, a := range g.mine() {
		if st := g.state(name); a.Name == name && st.Old && st.Copy != nil && !st.standing() && st.Conflict == "" {
			return g.takeOver(ctx, a, *st.Copy)
		}
	}
	return errors.New("that isn't needed now")
}

func (g *Guest) takeOver(ctx context.Context, a config.App, c Info) error {
	app, ok := g.mgr.App(a.Name)
	if !ok {
		return errors.New("no such app")
	}
	if err := app.StopAndWait(stopLimit); err != nil {
		return err
	}
	if got, err := inspect(ctx, g.copyPath(a.Name), len(a.StandIn.Data)); err != nil || got != c {
		return errors.Join(errors.New("the copy here is damaged"), err)
	}
	// Whatever is in its data folder now should be something we put there. Keep it anyway.
	if err := g.keepLocal(ctx, a, "replaced"); err != nil {
		return err
	}
	if err := replace(g.copyPath(a.Name), a.StandIn.Data); err != nil {
		return err
	}
	// Written down before it starts: from the first change on, this machine
	// has data nobody else does.
	g.change(a.Name, func(s *AppState) { s.Since, s.Base, s.Error, s.Old = g.now(), &c, "", false })
	g.show(a.Name)
	g.logf("stand-in: %s is away; running %s here", a.StandIn.For, a.Name)
	return app.Do("start")
}

// keepLocal saves the data that's here, if there is any.
func (g *Guest) keepLocal(ctx context.Context, a config.App, why string) error {
	for _, d := range a.StandIn.Data {
		if _, err := os.Stat(d); err != nil {
			return nil
		}
	}
	_, err := pack(ctx, a.StandIn.Data, filepath.Join(g.dir, fmt.Sprintf("%s-%s-%s.zip", a.Name, g.now().Format("20060102-150405"), why)))
	tidy(g.dir, a.Name, 10)
	return err
}

// handBack stops the app here and returns its data, if it changed. If it
// can't be delivered it's tried again at the next look; the app stays stopped
// until then, because its home is up and may be running it.
func (g *Guest) handBack(ctx context.Context, a config.App) {
	st := g.state(a.Name)
	app, ok := g.mgr.App(a.Name)
	if !ok {
		return
	}
	later := func(err error) {
		why := "Couldn't hand it back yet: " + err.Error()
		if why != st.Error {
			g.logf("stand-in: handing %s back: %v (will keep trying)", a.Name, err)
		}
		g.change(a.Name, func(s *AppState) { s.Error = why })
	}
	if app.Status().State != supervisor.Stopped {
		g.change(a.Name, func(s *AppState) { s.Paused = true })
	}
	if err := app.StopAndWait(stopLimit); err != nil {
		later(err)
		return
	}
	ours := filepath.Join(g.dir, fmt.Sprintf("%s-%s-returning.zip", a.Name, g.now().Format("20060102-150405")))
	info, err := pack(ctx, a.StandIn.Data, ours)
	if err != nil {
		later(err)
		return
	}
	if info.Version == st.Base.Version {
		os.Remove(ours)
		g.logf("stand-in: %s is back; nothing changed in %s here", a.StandIn.For, a.Name)
		g.change(a.Name, (*AppState).home)
		g.show(a.Name)
		// The home may be waiting to hear whether there's anything to return.
		g.nudge()
		return
	}
	switch no, err := g.deliver(ctx, a, ours, st, false); {
	case err != nil:
		os.Remove(ours)
		later(err)
	case no != nil:
		g.logf("stand-in: %s: %s; both copies are kept", a.Name, no.Why)
		g.change(a.Name, func(s *AppState) {
			s.home()
			s.Conflict, s.Kept = no.Why, filepath.Base(ours)
		})
		g.show(a.Name)
	default:
		g.delivered(a, ours, info)
	}
}

// home: no longer standing in.
func (s *AppState) home() {
	s.Since, s.Base, s.Paused, s.Conflict, s.Kept, s.Error = time.Time{}, nil, false, "", "", ""
}

func (g *Guest) delivered(a config.App, zip string, info Info) {
	g.logf("stand-in: handed %s's data back to %s", a.Name, a.StandIn.For)
	// What was handed back is now what the home has: the next stand-in can start from it.
	if err := receiveCopy(zip, g.copyPath(a.Name)); err != nil {
		g.logf("stand-in: %v", err)
	}
	g.change(a.Name, func(s *AppState) {
		s.home()
		s.Copy, s.CopyAt = &info, g.now()
	})
	g.show(a.Name)
	tidy(g.dir, a.Name, 10)
}

func receiveCopy(from, to string) error {
	b, err := os.ReadFile(from)
	if err == nil {
		err = os.WriteFile(to+".new", b, 0o600)
	}
	if err == nil {
		err = os.Rename(to+".new", to)
	}
	return err
}

// deliver sends a copy home. A refusal means both sides changed.
func (g *Guest) deliver(ctx context.Context, a config.App, zip string, st AppState, force bool) (*refusal, error) {
	f, err := os.Open(zip)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	head := http.Header{"X-Homebase-Sha256": {hex.EncodeToString(h.Sum(nil))}}
	if force {
		head.Set("X-Homebase-Force", "1")
		head.Set("X-Homebase-Handover", "chosen "+filepath.Base(zip))
	} else {
		head.Set("X-Homebase-Base", st.Base.Version)
		head.Set("X-Homebase-Handover", st.Since.UTC().Format(time.RFC3339Nano))
	}
	err = g.call(ctx, http.MethodPut, a.StandIn.For, a.Name, f, head, func(*http.Response) error { return nil })
	var no *refusal
	if errors.As(err, &no) && no.Conflict {
		return no, nil
	}
	return nil, err
}

// Choose settles a conflict: keep "here" sends this machine's version home
// (which saves its own first); "home" leaves home as it is. This machine's
// version stays in its stand-in folder either way.
func (g *Guest) Choose(ctx context.Context, name, keep string) error {
	g.work.Lock()
	defer g.work.Unlock()
	st := g.state(name)
	if st.Conflict == "" {
		return errors.New("there's nothing to choose for this app")
	}
	for _, a := range g.mine() {
		if a.Name != name {
			continue
		}
		switch keep {
		case "home":
			g.change(name, func(s *AppState) { s.Conflict, s.Kept = "", "" })
			g.show(name)
			g.nudge()
			return nil
		case "here":
			kept := filepath.Join(g.dir, st.Kept)
			info, err := inspect(ctx, kept, len(a.StandIn.Data))
			if err != nil {
				return err
			}
			if no, err := g.deliver(ctx, a, kept, st, true); err != nil {
				return err
			} else if no != nil {
				return errors.New(no.Why)
			}
			g.delivered(a, kept, info)
			return nil
		}
	}
	return errors.New("no such app or choice")
}

func (g *Guest) nudge() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// call makes a request to a home's stand-in API.
func (g *Guest) call(ctx context.Context, method, peer, app string, body io.Reader, head http.Header, read func(*http.Response) error) error {
	u := g.urls[peer] + "api/peer/standin"
	if app != "" {
		u += "/" + url.PathEscape(app)
	}
	if f, ok := body.(*os.File); ok {
		body = io.NopCloser(f)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	for k, v := range head {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("X-Homebase-Machine", g.me)
	res, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return read(res)
	}
	no := &refusal{}
	if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(no) != nil || no.Why == "" {
		no.Why = peer + " answered " + res.Status
		if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
			no.Why = peer + "'s homebase isn't set up to share its apps"
		}
	}
	return no
}

// ---- state ----

func (g *Guest) state(app string) AppState {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.apps[app]; s != nil {
		return *s
	}
	return AppState{}
}

func (g *Guest) change(app string, f func(*AppState)) {
	g.mu.Lock()
	s := g.apps[app]
	if s == nil {
		s = &AppState{}
		g.apps[app] = s
	}
	f(s)
	data, _ := json.MarshalIndent(g.apps, "", "  ")
	g.mu.Unlock()
	err := os.WriteFile(g.statePath()+".tmp", data, 0o600)
	if err == nil {
		err = os.Rename(g.statePath()+".tmp", g.statePath())
	}
	if err != nil {
		g.logf("stand-in: saving state: %v", err)
	}
}

// MayStart refuses to start an app by hand while its home has it: changes
// made here then would clash with the home's.
func (g *Guest) MayStart(name string) error {
	for _, a := range g.mine() {
		if a.Name == name && !g.state(name).standing() {
			return fmt.Errorf("%s runs on %s. It starts here by itself if %s is away", a.Title, a.StandIn.For, a.StandIn.For)
		}
	}
	return nil
}

func (g *Guest) View() map[string]AppState {
	out := map[string]AppState{}
	for _, a := range g.mine() {
		s := g.state(a.Name)
		s.For = a.StandIn.For
		out[a.Name] = s
	}
	return out
}

func (g *Guest) Problems() []alerts.Problem {
	var out []alerts.Problem
	for _, a := range g.mine() {
		s := g.state(a.Name)
		switch {
		case s.Conflict != "":
			out = append(out, alerts.Problem{Key: "standin conflict " + a.Name, Title: a.Title + " changed in two places", Detail: "While standing in for " + s.For + ": " + s.Conflict + ". Choose which to keep on the dashboard.", Fixed: a.Title + " is settled", Priority: "high"})
		case s.Old:
			out = append(out, alerts.Problem{Key: "standin old " + a.Name, Title: a.Title + " isn't running anywhere", Detail: s.Error + " (it's from " + s.CopyAt.Format("Mon 2 Jan 15:04") + "). You can start it from that copy on the dashboard.", Fixed: a.Title + " is sorted out", Priority: "default"})
		case s.Paused && s.Error != "":
			out = append(out, alerts.Problem{Key: "standin return " + a.Name, Title: a.Title + " hasn't gone back to " + s.For + " yet", Detail: s.Error, Fixed: a.Title + " went back to " + s.For, Priority: "high"})
		case s.standing():
			out = append(out, alerts.Problem{Key: "standin " + a.Name, Title: a.Title + " is now running", Detail: s.For + " is away. Its data is from " + s.CopyAt.Format("Mon 2 Jan 15:04") + ".", Fixed: a.Title + " went back to " + s.For + ", so it's no longer running", Priority: "default"})
		case !s.CopyAt.IsZero() && s.Error != "" && g.now().Sub(s.CopyAt) > copyStale && !strings.HasPrefix(s.Error, "Not standing in"):
			out = append(out, alerts.Problem{Key: "standin copy " + a.Name, Title: "The spare copy of " + a.Title + " is getting old", Detail: s.Error, Fixed: "The spare copy of " + a.Title + " is up to date", Priority: "default"})
		}
	}
	return out
}

// Register adds:
//
//	POST /api/standin/{app}/keep/{which}   settle a conflict: "here" or "home"
//	POST /api/standin/{app}/use            stand in though the copy may be old
func (g *Guest) Register(mux *http.ServeMux, allowed func(*http.Request) bool) {
	button := func(do func(ctx context.Context, r *http.Request) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !allowed(r) {
				reply(w, http.StatusForbidden, refusal{Why: "request not from the dashboard"})
				return
			}
			if err := do(context.WithoutCancel(r.Context()), r); err != nil {
				reply(w, http.StatusConflict, refusal{Why: err.Error()})
				return
			}
			reply(w, http.StatusOK, g.View())
		}
	}
	mux.HandleFunc("POST /api/standin/{app}/keep/{which}", button(func(ctx context.Context, r *http.Request) error {
		return g.Choose(ctx, r.PathValue("app"), r.PathValue("which"))
	}))
	mux.HandleFunc("POST /api/standin/{app}/use", button(func(ctx context.Context, r *http.Request) error {
		return g.Use(ctx, r.PathValue("app"))
	}))
}

// tailscaleOnline asks Tailscale whether this machine is connected.
func tailscaleOnline(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tailscale", "status", "--json")
	quiet.Hide(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("tailscale status: %w", err)
	}
	var st struct {
		BackendState string
		Self         struct{ Online bool }
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return false, err
	}
	return st.BackendState == "Running" && st.Self.Online, nil
}
