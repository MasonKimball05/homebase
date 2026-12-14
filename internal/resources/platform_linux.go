package resources

import "os"

func newPlatform() platform {
	return &procfs{root: "/proc", pageSize: uint64(os.Getpagesize())}
}
