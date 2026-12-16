package monitor

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The kernel drivers that report a processor's temperature, best first:
// Intel, AMD (twice), and ARM boards.
var cpuSensors = []string{"coretemp", "k10temp", "zenpower", "cpu_thermal"}

// cpuTemp reads Linux's /sys (root, so tests can fake it). Elsewhere the
// folder isn't there and there's simply no reading. (Windows only tells
// administrators, and homebase isn't one.)
func cpuTemp(root string) (float64, bool) {
	best, rank := 0.0, len(cpuSensors)
	chips, _ := filepath.Glob(filepath.Join(root, "class/hwmon/hwmon*"))
	for _, chip := range chips {
		r := slices.Index(cpuSensors, read(chip, "name"))
		if r < 0 || r >= rank {
			continue
		}
		if t, ok := chipTemp(chip); ok {
			best, rank = t, r
		}
	}
	if rank < len(cpuSensors) {
		return best, true
	}
	zones, _ := filepath.Glob(filepath.Join(root, "class/thermal/thermal_zone*"))
	for _, z := range zones {
		if kind := read(z, "type"); kind == "x86_pkg_temp" || strings.HasPrefix(kind, "cpu") {
			if t, ok := milli(read(z, "temp")); ok {
				return t, true
			}
		}
	}
	return 0, false
}

// chipTemp prefers the whole-processor reading; the others are single cores.
func chipTemp(chip string) (float64, bool) {
	labels, _ := filepath.Glob(filepath.Join(chip, "temp*_label"))
	for _, l := range labels {
		name := read(l, "")
		if strings.HasPrefix(name, "Package id") || name == "Tctl" || name == "Tdie" {
			return milli(read(strings.TrimSuffix(l, "_label")+"_input", ""))
		}
	}
	return milli(read(chip, "temp1_input"))
}

func read(dir, file string) string {
	b, _ := os.ReadFile(filepath.Join(dir, file))
	return strings.TrimSpace(string(b))
}

// milli: the kernel counts in thousandths of a degree.
func milli(s string) (float64, bool) {
	n, err := strconv.Atoi(s)
	return float64(n) / 1000, err == nil && n > 0
}
