package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/resources"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

// A manager whose app is never run: enough to exercise the HTTP layer.
func newServer(t *testing.T) http.Handler {
	t.Helper()
	cfg := config.Config{LogDir: t.TempDir(), Apps: []config.App{{Name: "web", Title: "Web", Dir: t.TempDir(), Command: "x"}}}
	return New(supervisor.NewManager(cfg)).Handler()
}

func do(h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestStatusListsApps(t *testing.T) {
	rec := do(newServer(t), "GET", "/api/status", nil)
	var v statusView
	if err := json.NewDecoder(rec.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if len(v.Apps) != 1 || v.Apps[0].Name != "web" || v.Apps[0].State != supervisor.Stopped {
		t.Errorf("status: %+v", v)
	}
}

func TestActionsNeedTheDashboardHeader(t *testing.T) {
	h := newServer(t)
	tests := []struct {
		name    string
		path    string
		headers map[string]string
		want    int
	}{
		{"no header (plain form post from another site)", "/api/apps/web/start", nil, http.StatusForbidden},
		{"header but cross-site", "/api/apps/web/start", map[string]string{"X-Homebase": "1", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"from the dashboard", "/api/apps/web/start", map[string]string{"X-Homebase": "1", "Sec-Fetch-Site": "same-origin"}, http.StatusAccepted},
		{"unknown app", "/api/apps/nope/start", map[string]string{"X-Homebase": "1"}, http.StatusNotFound},
		{"unknown action", "/api/apps/web/delete", map[string]string{"X-Homebase": "1"}, http.StatusConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if rec := do(h, "POST", tc.path, tc.headers); rec.Code != tc.want {
				t.Errorf("got %d, want %d (%s)", rec.Code, tc.want, rec.Body)
			}
		})
	}
}

func TestGetCantTriggerActions(t *testing.T) {
	// e.g. <img src="http://arkans-pc1:8090/api/apps/web/stop"> on some page
	if rec := do(newServer(t), "GET", "/api/apps/web/stop", nil); rec.Code == http.StatusAccepted {
		t.Error("GET triggered an action")
	}
}

func TestDashboardHasCSP(t *testing.T) {
	rec := do(newServer(t), "GET", "/", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>homebase</title>") {
		t.Fatalf("index: %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Error("missing CSP")
	}
}

func TestStatusIncludesResourcesWhenAvailable(t *testing.T) {
	cfg := config.Config{LogDir: t.TempDir(), Apps: []config.App{{Name: "web", Title: "Web", Dir: t.TempDir(), Command: "x"}}}
	snap := resources.Snapshot{CPUPercent: 12.5, MemUsedBytes: 8 << 30, MemTotalBytes: 32 << 30,
		Apps: map[string]resources.AppUsage{"web": {CPUPercent: 3, MemoryBytes: 200 << 20, Processes: 2}}}
	h := New(supervisor.NewManager(cfg)).WithResources(func() (resources.Snapshot, bool) { return snap, true }).Handler()

	var v statusView
	if err := json.NewDecoder(do(h, "GET", "/api/status", nil).Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.Resources == nil || v.Resources.CPUPercent != 12.5 || v.Resources.Apps["web"].Processes != 2 {
		t.Fatalf("resources: %+v", v.Resources)
	}

	// No readings yet (or not Windows): the field is left out entirely.
	h = New(supervisor.NewManager(cfg)).WithResources(func() (resources.Snapshot, bool) { return resources.Snapshot{}, false }).Handler()
	if body := do(h, "GET", "/api/status", nil).Body.String(); strings.Contains(body, `"resources"`) {
		t.Fatalf("expected no resources field: %s", body)
	}
}

func TestChatIsOffWithoutAnAISection(t *testing.T) {
	rec := do(newServer(t), "GET", "/api/ai", nil)
	if !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Errorf("api/ai: %s", rec.Body)
	}
	if rec := do(newServer(t), "POST", "/ollama/api/chat", map[string]string{"X-Homebase": "1"}); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("chat proxy answered %d with chat off", rec.Code)
	}
}

type fakeAI struct{ allowed func(*http.Request) bool }

func (f *fakeAI) Register(mux *http.ServeMux, allowed func(*http.Request) bool) {
	f.allowed = allowed
	mux.HandleFunc("GET /api/ai", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"enabled":true}`)) })
}

func TestChatUsesTheDashboardCheck(t *testing.T) {
	cfg := config.Config{LogDir: t.TempDir()}
	f := &fakeAI{}
	New(supervisor.NewManager(cfg)).WithAI(f).Handler()
	req := httptest.NewRequest("POST", "/ollama/api/chat", nil)
	if f.allowed(req) {
		t.Error("a request without X-Homebase must be refused")
	}
	req.Header.Set("X-Homebase", "1")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if f.allowed(req) {
		t.Error("a cross-site request must be refused")
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if !f.allowed(req) {
		t.Error("the dashboard's own request must be allowed")
	}
}

func TestExtraPartsAndReload(t *testing.T) {
	cfg := config.Config{LogDir: t.TempDir(), Apps: []config.App{{Name: "web", Title: "Web", Dir: t.TempDir(), Command: "x"}}}
	var says error
	s := New(supervisor.NewManager(cfg)).With("monitor", func() any { return map[string]int{"disks": 2} }, nil).
		WithReload(func() (supervisor.Changes, error) { return supervisor.Changes{Added: []string{"new"}}, says })
	h := s.Handler()
	if body := do(h, "GET", "/api/status", nil).Body.String(); !strings.Contains(body, `"extra":{"monitor":{"disks":2}}`) {
		t.Errorf("status: %s", body)
	}
	if body := do(newServer(t), "GET", "/api/status", nil).Body.String(); strings.Contains(body, "extra") {
		t.Error("nothing switched on, yet status has extra parts")
	}
	ours := map[string]string{"X-Homebase": "1"}
	for _, c := range []struct {
		err     error
		headers map[string]string
		want    int
	}{{nil, ours, 200}, {nil, nil, 403}, {errors.New("typo"), ours, 400}, {ErrNeedsRestart, ours, 409}} {
		says = c.err
		if rec := do(h, "POST", "/api/reload", c.headers); rec.Code != c.want {
			t.Errorf("reload with %v: %d, want %d", c.err, rec.Code, c.want)
		}
	}
}
