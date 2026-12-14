package resources

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// procfs reads the numbers from Linux's /proc, where the kernel presents
// itself as text files. It's built on every OS (root is a parameter), so its
// tests run on the Mac too; only platform_linux.go uses it for real.
type procfs struct {
	root     string // "/proc"
	pageSize uint64

	// When the machine booted. Read once: the kernel works it out from the
	// clock, so it can shift by a second when the time is corrected, and a
	// process's Created must not change while it runs.
	bootOnce sync.Once
	boot     time.Time
	bootErr  error
}

// /proc counts CPU time in ticks of 1/100 s (USER_HZ, the same on every
// architecture Go supports).
const tick = time.Second / 100

func (p *procfs) system() (cpuTimes, memInfo, error) {
	cpu, err := p.cpuTimes()
	if err != nil {
		return cpuTimes{}, memInfo{}, err
	}
	mem, err := p.memInfo()
	return cpu, mem, err
}

// statLine returns the fields after key on its line in /proc/stat.
func (p *procfs) statLine(key string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(p.root, "stat"))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == key {
			return f[1:], nil
		}
	}
	return nil, fmt.Errorf("no %q line in /proc/stat", key)
}

// cpuTimes reads the "cpu" line: user nice system idle iowait irq softirq
// steal guest guest_nice. (Guest time is already counted in user.)
func (p *procfs) cpuTimes() (cpuTimes, error) {
	f, err := p.statLine("cpu")
	if err != nil {
		return cpuTimes{}, err
	}
	var t [8]time.Duration
	for i := range t {
		if i >= len(f) {
			break // an old kernel without the later columns
		}
		n, err := strconv.ParseUint(f[i], 10, 64)
		if err != nil {
			return cpuTimes{}, fmt.Errorf("/proc/stat: %w", err)
		}
		t[i] = time.Duration(n) * tick
	}
	user, nice, system, idle, iowait, irq, softirq, steal := t[0], t[1], t[2], t[3], t[4], t[5], t[6], t[7]
	return cpuTimes{
		Idle: idle + iowait, // waiting for a disk isn't work
		User: user + nice,
		// Kernel includes Idle, as on Windows: systemCPU relies on it.
		Kernel: system + irq + softirq + steal + idle + iowait,
	}, nil
}

// memInfo uses MemAvailable, not MemFree: Linux fills spare memory with file
// cache that it gives back the moment an app wants it.
func (p *procfs) memInfo() (memInfo, error) {
	data, err := os.ReadFile(filepath.Join(p.root, "meminfo"))
	if err != nil {
		return memInfo{}, err
	}
	var m memInfo
	for line := range strings.Lines(string(data)) {
		f := strings.Fields(line) // "MemTotal:  16303428 kB"
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			m.Total = kb * 1024
		case "MemAvailable:":
			m.Available = kb * 1024
		}
	}
	if m.Total == 0 {
		return memInfo{}, errors.New("no MemTotal in /proc/meminfo")
	}
	return m, nil
}

// pidStat is what we use from /proc/<pid>/stat.
type pidStat struct {
	ppid   uint32
	cpu    time.Duration // user + system
	start  time.Duration // after boot
	memory uint64        // resident
}

func (p *procfs) pidStat(pid uint32) (pidStat, bool) {
	data, err := os.ReadFile(filepath.Join(p.root, strconv.FormatUint(uint64(pid), 10), "stat"))
	if err != nil {
		return pidStat{}, false // it exited
	}
	// "1234 (some name) S 1 ...": the name can hold spaces and brackets, so
	// count fields from the last ")". f[0] is the 3rd field in proc(5).
	_, rest, ok := bytes.Cut(data, []byte("("))
	end := bytes.LastIndexByte(rest, ')')
	if !ok || end < 0 {
		return pidStat{}, false
	}
	f := strings.Fields(string(rest[end+1:]))
	if len(f) < 22 {
		return pidStat{}, false
	}
	num := func(field int) uint64 { // numbered as in proc(5)
		n, _ := strconv.ParseUint(f[field-3], 10, 64)
		return n
	}
	return pidStat{
		ppid:   uint32(num(4)),
		cpu:    time.Duration(num(14)+num(15)) * tick,
		start:  time.Duration(num(22)) * tick,
		memory: num(24) * p.pageSize,
	}, true
}

func (p *procfs) processes() ([]procLink, error) {
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return nil, err
	}
	var out []procLink
	for _, e := range entries {
		pid, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil {
			continue // "meminfo", "sys"...: only processes are numbers
		}
		if st, ok := p.pidStat(uint32(pid)); ok {
			out = append(out, procLink{PID: uint32(pid), PPID: st.ppid})
		}
	}
	return out, nil
}

func (p *procfs) bootTime() (time.Time, error) {
	p.bootOnce.Do(func() {
		f, err := p.statLine("btime")
		if err != nil {
			p.bootErr = err
			return
		}
		sec, err := strconv.ParseInt(f[0], 10, 64)
		p.boot, p.bootErr = time.Unix(sec, 0), err
	})
	return p.boot, p.bootErr
}

func (p *procfs) stats(pid uint32) (procStats, bool) {
	boot, err := p.bootTime()
	if err != nil {
		return procStats{}, false
	}
	st, ok := p.pidStat(pid)
	if !ok {
		return procStats{}, false
	}
	return procStats{Created: boot.Add(st.start), CPU: st.cpu, Memory: st.memory}, true
}
