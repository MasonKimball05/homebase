// Package peers watches other machines running homebase. If a whole machine
// goes down, nothing on it can say so; another one can.
package peers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/supervisor"
)

const checkEvery = 20 * time.Second

// Machine is how one peer is doing, for the dashboard.
type Machine struct {
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Checked  bool      `json:"checked"` // false until the first look
	Up       bool      `json:"up"`
	Running  int       `json:"running"` // apps that are up, of Apps
	Apps     int       `json:"apps"`
	LastSeen time.Time `json:"last_seen,omitzero"`
	Error    string    `json:"error,omitempty"`

	alertAfter time.Duration
	// missed counts checks failed in a row. Time alone would mislead: a PC
	// waking up after a night's sleep last saw everyone eight hours ago.
	missed int
}

type Service struct {
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	machines []Machine
}

func New(cfg []config.Peer) *Service {
	s := &Service{client: &http.Client{Timeout: 8 * time.Second}, now: time.Now}
	for _, p := range cfg {
		s.machines = append(s.machines, Machine{Name: p.Name, URL: p.URL, alertAfter: time.Duration(p.AlertAfterMin) * time.Minute})
	}
	return s
}

func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		s.Check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Check looks at every machine once, all at the same time.
func (s *Service) Check(ctx context.Context) {
	var wg sync.WaitGroup
	for i, m := range s.View() {
		wg.Go(func() {
			running, apps, err := s.look(ctx, m.URL)
			if ctx.Err() != nil {
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			now := &s.machines[i]
			now.Checked, now.Up, now.Error = true, err == nil, ""
			if err != nil {
				now.missed++
				now.Error = err.Error()
				return
			}
			now.missed, now.LastSeen, now.Running, now.Apps = 0, s.now(), running, apps
		})
	}
	wg.Wait()
}

func (s *Service) look(ctx context.Context, base string) (running, apps int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"api/status", nil)
	if err != nil {
		return 0, 0, err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer res.Body.Close()
	var v struct {
		Apps []supervisor.Status `json:"apps"`
	}
	if res.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("it answered %s", res.Status)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&v); err != nil {
		return 0, 0, fmt.Errorf("that isn't homebase: %w", err)
	}
	for _, a := range v.Apps {
		if a.Standby {
			continue // it's another machine's app
		}
		apps++
		healthy := a.Health == nil || a.Health.OK
		if a.State == supervisor.Running && healthy || a.State == supervisor.External && a.ExternalOK {
			running++
		}
	}
	return running, apps, nil
}

func (s *Service) View() []Machine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Machine{}, s.machines...)
}

// Problems: machines that have been gone longer than you said you'd put up with.
func (s *Service) Problems() []alerts.Problem {
	var out []alerts.Problem
	for _, m := range s.View() {
		if m.alertAfter <= 0 || time.Duration(m.missed)*checkEvery < m.alertAfter {
			continue
		}
		detail := "It hasn't answered since homebase started here."
		if !m.LastSeen.IsZero() {
			detail = "Last seen " + m.LastSeen.Format("Mon 2 Jan 15:04") + "."
		}
		out = append(out, alerts.Problem{Key: "peer " + m.Name, Title: m.Name + " isn't answering, says homebase", Detail: detail, Fixed: m.Name + " is back, says homebase", Priority: "urgent"})
	}
	return out
}
