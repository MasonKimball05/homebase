//go:build !windows

// Package quiet keeps helper programs (git, python) from flashing a console
// window on Windows.
package quiet

import "os/exec"

func Hide(*exec.Cmd) {}
