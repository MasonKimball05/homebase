package monitor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MasonKimball05/homebase/internal/config"
)

func TestDiskAlertsDontFlap(t *testing.T) {
	s := New(config.Monitor{DiskAlertPercent: 90, TempAlertC: 90, Disks: []string{"/media"}}, func() []string { return []string{"/home/me", "/srv", "/not/there"} })
	pct := 89.0
	s.temp = func() (float64, bool) { return 0, false }
	s.disk = func(p string) (Disk, string, error) {
		switch p {
		case "/not/there":
			return Disk{}, "", errors.New("no such folder")
		case "/media":
			return Disk{Name: "/media", TotalBytes: 100, Percent: 10}, "2", nil
		}
		return Disk{Name: "/", UsedBytes: 1, TotalBytes: 100, Percent: pct}, "1", nil
	}
	for _, step := range []struct {
		pct  float64
		want int
	}{{89, 0}, {90, 1}, {89.5, 1}, {88, 1}, {86, 0}, {89, 0}, {95, 1}} {
		pct = step.pct
		s.Check()
		if p := s.Problems(); len(p) != step.want {
			t.Errorf("at %v%%: %+v, want %d", step.pct, p, step.want)
		}
	}
	if v := s.View(); len(v.Disks) != 2 || v.TempC != nil {
		t.Errorf("want / (once) and /media, no temperature: %+v", v)
	}
}

func TestHotMeansForAWhile(t *testing.T) {
	s := New(config.Monitor{DiskAlertPercent: 90, TempAlertC: 90}, func() []string { return nil })
	temp := 95.0
	s.temp = func() (float64, bool) { return temp, true }
	run := func(n int) int {
		for range n {
			s.Check()
		}
		return len(s.Problems())
	}
	if run(hotChecks-1) != 0 || run(1) != 1 {
		t.Error("should report it after five minutes, not before")
	}
	temp = 80
	if run(hotChecks-1) != 1 || run(1) != 0 {
		t.Error("and that it's over after five cooler ones")
	}
}

func TestRealDisk(t *testing.T) {
	d, id, err := diskOf(t.TempDir())
	if err != nil || id == "" || d.Name == "" || d.TotalBytes == 0 || d.Percent <= 0 || d.Percent > 100 {
		t.Errorf("%+v, %q, %v", d, id, err)
	}
}

func TestCPUTemp(t *testing.T) {
	sys := func(files ...string) string {
		root := t.TempDir()
		for _, f := range files {
			name, body, _ := strings.Cut(f, "=")
			p := filepath.Join(root, "class", name)
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			_ = os.WriteFile(p, []byte(body+"\n"), 0o644)
		}
		return root
	}
	for _, c := range []struct {
		what string
		root string
		want float64
		ok   bool
	}{
		{"Intel, with a warmer SSD listed first", sys("hwmon/hwmon0/name=nvme", "hwmon/hwmon0/temp1_input=71000",
			"hwmon/hwmon1/name=coretemp", "hwmon/hwmon1/temp2_label=Core 0", "hwmon/hwmon1/temp2_input=50000",
			"hwmon/hwmon1/temp1_label=Package id 0", "hwmon/hwmon1/temp1_input=54000"), 54, true},
		{"AMD", sys("hwmon/hwmon3/name=k10temp", "hwmon/hwmon3/temp1_label=Tctl", "hwmon/hwmon3/temp1_input=47250"), 47.25, true},
		{"only thermal zones", sys("thermal/thermal_zone0/type=acpitz", "thermal/thermal_zone0/temp=27800",
			"thermal/thermal_zone1/type=x86_pkg_temp", "thermal/thermal_zone1/temp=61000"), 61, true},
		{"a virtual machine", sys("thermal/cooling_device0/type=Processor"), 0, false},
	} {
		if got, ok := cpuTemp(c.root); got != c.want || ok != c.ok {
			t.Errorf("%s: %v, %v; want %v, %v", c.what, got, ok, c.want, c.ok)
		}
	}
}
