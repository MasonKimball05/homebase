package monitor

import (
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var procGetDiskFreeSpaceExW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

// diskOf finds the drive a folder is on. id is the same for folders sharing one.
func diskOf(path string) (Disk, string, error) {
	name := strings.ToUpper(filepath.VolumeName(path))
	p, err := syscall.UTF16PtrFromString(name + `\`)
	if err != nil {
		return Disk{}, "", err
	}
	var available, total, free uint64
	if ok, _, err := procGetDiskFreeSpaceExW.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&available)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&free))); ok == 0 {
		return Disk{}, "", err
	}
	d := Disk{Name: name, UsedBytes: total - free, TotalBytes: total}
	if total > 0 {
		d.Percent = float64(d.UsedBytes) / float64(total) * 100
	}
	return d, name, nil
}
