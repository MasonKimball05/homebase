//go:build !windows

package monitor

import (
	"path/filepath"
	"strconv"
	"syscall"
)

// diskOf finds the disk a folder is on. id is the same for folders sharing one.
func diskOf(path string) (Disk, string, error) {
	var fs syscall.Statfs_t
	var st syscall.Stat_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return Disk{}, "", err
	}
	if err := syscall.Stat(path, &st); err != nil {
		return Disk{}, "", err
	}
	// Its name is the topmost folder still on it: where it's mounted.
	name, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Disk{}, "", err
	}
	for name != "/" {
		var up syscall.Stat_t
		if syscall.Stat(filepath.Dir(name), &up) != nil || up.Dev != st.Dev {
			break
		}
		name = filepath.Dir(name)
	}
	block := blockSize(&fs)
	used := (fs.Blocks - fs.Bfree) * block
	// Some of what's free is set aside for root; df leaves it out, and so do we.
	usable := used + uint64(fs.Bavail)*block
	d := Disk{Name: name, UsedBytes: used, TotalBytes: usable}
	if usable > 0 {
		d.Percent = float64(used) / float64(usable) * 100
	}
	return d, strconv.FormatUint(uint64(st.Dev), 10), nil
}
