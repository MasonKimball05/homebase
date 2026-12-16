package peers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MasonKimball05/homebase/internal/config"
)

func TestPeers(t *testing.T) {
	up := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up || r.URL.Path != "/api/status" {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"apps":[
			{"name":"a","state":"running","health":{"ok":true}},
			{"name":"b","state":"running","health":{"ok":false}},
			{"name":"c","state":"external","external_ok":true},
			{"name":"d","state":"running"},
			{"name":"e","state":"crashed"}]}`))
	}))
	defer srv.Close()
	s := New([]config.Peer{{Name: "mini", URL: srv.URL + "/", AlertAfterMin: 2}, {Name: "pc", URL: srv.URL + "/"}})

	s.Check(t.Context())
	if m := s.View()[0]; !m.Up || m.Running != 3 || m.Apps != 5 {
		t.Errorf("mini: %+v, want 3 of 5 up", m)
	}
	up = false
	for range 5 {
		s.Check(t.Context())
	}
	if p := s.Problems(); len(p) != 0 || s.View()[0].Up {
		t.Errorf("under two minutes: %+v", p)
	}
	s.Check(t.Context())
	// Only mini: pc has no alert_after_min, so it's just shown.
	if p := s.Problems(); len(p) != 1 || !strings.Contains(p[0].Title, "mini") || !strings.Contains(p[0].Detail, "Last seen") {
		t.Errorf("after two minutes: %+v", p)
	}
	up = true
	s.Check(t.Context())
	if p := s.Problems(); len(p) != 0 {
		t.Errorf("back: %+v", p)
	}
}
