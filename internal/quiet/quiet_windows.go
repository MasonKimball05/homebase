//go:build windows

// Package quiet keeps helper programs (git, python) from flashing a console
// window on Windows.
package quiet

import (
	"os/exec"
	"syscall"
)

func Hide(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
