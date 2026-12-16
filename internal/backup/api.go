package backup

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Register adds:
//
//	POST /api/backups/run                  back everything up now
//	PUT  /api/peer/backups/{app}/{file}    another machine leaves a copy (token)
//
// View is in /api/status. There's deliberately no way to read a backup back.
func (s *Service) Register(mux *http.ServeMux, allowed func(*http.Request) bool) {
	mux.HandleFunc("POST /api/backups/run", func(w http.ResponseWriter, r *http.Request) {
		if !allowed(r) {
			reply(w, http.StatusForbidden, map[string]string{"error": "request not from the dashboard"})
			return
		}
		if s.View().Running {
			reply(w, http.StatusConflict, map[string]string{"error": "a backup is already running"})
			return
		}
		s.setRunning(true) // so the page shows it at once
		go s.BackUp(context.WithoutCancel(r.Context()))
		reply(w, http.StatusAccepted, s.View())
	})
	mux.HandleFunc("PUT /api/peer/backups/{app}/{file}", s.receive)
}

// receive stores another machine's backup in from-<machine>/<app>/. It takes
// the shared token, not the dashboard's header, and the names it's given must
// look exactly like our own, so nothing else can be written anywhere else.
func (s *Service) receive(w http.ResponseWriter, r *http.Request) {
	given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.cfg.AcceptBackups || s.token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(s.token)) != 1 {
		http.Error(w, "not accepting backups from you (check accept_backups and PEER_TOKEN)", http.StatusForbidden)
		return
	}
	app, file, from := r.PathValue("app"), r.PathValue("file"), r.Header.Get("X-Homebase-Machine")
	if _, ok := madeAt(app, file); !ok || from == "" || from != machineName(from) {
		http.Error(w, "that isn't a homebase backup", http.StatusBadRequest)
		return
	}
	dir := filepath.Join(s.cfg.Dir, "from-"+from, app)
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = writeWhole(filepath.Join(dir, file), http.MaxBytesReader(w, r.Body, maxUpload), r.Header.Get("X-Homebase-Sha256"))
	}
	if err != nil {
		s.logf("backups: receiving %s from %s: %v", file, from, err)
		http.Error(w, "couldn't store it: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := prune(dir, app, s.keep(), s.now()); err != nil {
		s.logf("backups: clearing out %s's old ones: %v", from, err)
	}
	s.logf("backups: received %s from %s", file, from)
	w.WriteHeader(http.StatusCreated)
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
