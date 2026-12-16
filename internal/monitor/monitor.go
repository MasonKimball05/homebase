// Package monitor watches two things that quietly stop a small always-on
// machine: a disk filling up, and running too hot.
package monitor

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/config"
)

const (
	checkEvery = 30 * time.Second
	hotChecks  = 10 // five minutes' worth: a busy moment isn't news
	diskMargin = 3  // percentage points below the limit before it counts as fixed
)

// Disk is one disk's space.
type Disk struct {
	Name       string  `json:"name"` // where it's mounted, or its drive letter
	UsedBytes  uint64  `json:"used_bytes"`
	TotalBytes uint64  `json:"total_bytes"`
	Percent    float64 `json:"percent"` // as df counts it: of what you could use
	Full       bool    `json:"full"`    // over the limit
}

type View struct {
	Disks []Disk   `json:"disks"`
	TempC *float64 `json:"temp_c,omitempty"` // the processor's; only on Linux
	Hot   bool     `json:"hot"`
}

type Service struct {
	cfg     config.Monitor
	folders func() []string // their disks are the ones to watch
	disk    func(path string) (d Disk, id string, err error)
	temp    func() (float64, bool)

	mu         sync.Mutex
	view       View
	full       map[string]bool // by disk name
	over, cool int             // checks in a row above, and not above, the limit
}

func New(cfg config.Monitor, folders func() []string) *Service {
	return &Service{cfg: cfg, folders: folders, disk: diskOf, temp: func() (float64, bool) { return cpuTemp("/sys") }, view: View{Disks: []Disk{}}, full: map[string]bool{}}
}

func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		s.Check()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Service) Check() {
	disks := []Disk{}
	seen := map[string]bool{}
	for _, f := range append(s.folders(), s.cfg.Disks...) {
		d, id, err := s.disk(f)
		if err != nil || seen[id] || d.TotalBytes == 0 {
			continue // an app's folder that isn't there yet, or the same disk again
		}
		seen[id] = true
		disks = append(disks, d)
	}
	temp, known := s.temp()

	s.mu.Lock()
	defer s.mu.Unlock()
	limit := float64(s.cfg.DiskAlertPercent)
	full := map[string]bool{}
	for i := range disks {
		d := &disks[i]
		d.Full = d.Percent >= limit || s.full[d.Name] && d.Percent > limit-diskMargin
		full[d.Name] = d.Full
	}
	s.view.Disks, s.full = disks, full
	s.view.TempC = nil
	if !known {
		return
	}
	temp = math.Round(temp)
	s.view.TempC = &temp
	if temp >= float64(s.cfg.TempAlertC) {
		s.over, s.cool = s.over+1, 0
	} else {
		s.over, s.cool = 0, s.cool+1
	}
	if s.over >= hotChecks {
		s.view.Hot = true
	} else if s.cool >= hotChecks {
		s.view.Hot = false
	}
}

func (s *Service) View() View {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.view
	v.Disks = slices.Clone(v.Disks)
	return v
}

func (s *Service) Problems() []alerts.Problem {
	var out []alerts.Problem
	v := s.View()
	for _, d := range v.Disks {
		if d.Full {
			out = append(out, alerts.Problem{Key: "disk " + d.Name, Title: fmt.Sprintf("Disk %s is %.0f%% full", d.Name, d.Percent), Detail: fmt.Sprintf("%.1f GB left.", float64(d.TotalBytes-d.UsedBytes)/(1<<30)), Fixed: "Disk " + d.Name + " has room again", Priority: "high"})
		}
	}
	if v.Hot && v.TempC != nil {
		out = append(out, alerts.Problem{Key: "temperature", Title: fmt.Sprintf("The processor has been over %d °C for 5 minutes", s.cfg.TempAlertC), Detail: fmt.Sprintf("It's at %.0f °C. Check the fan, dust, and which app is busy.", *v.TempC), Fixed: "The processor has cooled down", Priority: "high"})
	}
	return out
}
