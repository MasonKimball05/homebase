package resources

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fakeProc(t *testing.T, files map[string]string) *procfs {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &procfs{root: root, pageSize: 4096}
}

const meminfo = "MemTotal:       16000000 kB\nMemFree:          500000 kB\nMemAvailable:   12000000 kB\n"

func TestProcfsSystem(t *testing.T) {
	before := fakeProc(t, map[string]string{
		"meminfo": meminfo,
		"stat":    "cpu  1000 0 500 8000 500 0 0 0 0 0\ncpu0 1 2 3 4 5 6 7 8 9 10\nbtime 1700000000\n",
	})
	// 100 ticks later: 20 user, 5 system, 60 idle, 15 waiting for a disk.
	after := fakeProc(t, map[string]string{
		"meminfo": meminfo,
		"stat":    "cpu  1020 0 505 8060 515 0 0 0 0 0\nbtime 1700000000\n",
	})
	a, mem, err := before.system()
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := after.system()
	if err != nil {
		t.Fatal(err)
	}
	if got := systemCPU(a, b); got != 25 {
		t.Errorf("CPU = %v%%, want 25 (only user and system time are work)", got)
	}
	if mem.Total != 16000000*1024 || mem.Available != 12000000*1024 {
		t.Errorf("memory = %+v, want MemTotal and MemAvailable (not MemFree)", mem)
	}
}

func TestProcfsProcesses(t *testing.T) {
	// Fields after the name: state ppid pgrp session tty tpgid flags minflt
	// cminflt majflt cmajflt utime stime cutime cstime priority nice threads
	// itrealvalue starttime vsize rss.
	p := fakeProc(t, map[string]string{
		"stat":    "cpu 1 1 1 1\nbtime 1700000000\n",
		"meminfo": meminfo,
		"42/stat": "42 (ruby) S 1 42 42 0 -1 0 0 0 0 0 150 50 0 0 20 0 1 0 500 999999 256 0\n",
		// A name made to break naive splitting.
		"43/stat": "43 (tmux: (1) x) y) S 42 42 42 0 -1 0 0 0 0 0 10 0 0 0 20 0 1 0 600 999999 1 0\n",
		"sys/x":   "",
	})
	links, err := p.processes()
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 2 || links[0] != (procLink{PID: 42, PPID: 1}) || links[1] != (procLink{PID: 43, PPID: 42}) {
		t.Errorf("processes = %+v", links)
	}
	st, ok := p.stats(42)
	want := procStats{Created: time.Unix(1700000005, 0), CPU: 2 * time.Second, Memory: 256 * 4096}
	if !ok || st != want {
		t.Errorf("stats(42) = %+v, %v; want %+v", st, ok, want)
	}
	if _, ok := p.stats(99); ok {
		t.Error("stats of a process that's gone should say so")
	}
}
