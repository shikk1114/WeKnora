//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// applyDocreaderHiddenWindow keeps the bundled docreader console from flashing
// a window when the desktop app starts it.
func applyDocreaderHiddenWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
