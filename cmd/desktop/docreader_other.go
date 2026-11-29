//go:build !windows

package main

import "os/exec"

// applyDocreaderHiddenWindow is a no-op outside Windows, where the desktop
// binary does not start docreader itself.
func applyDocreaderHiddenWindow(cmd *exec.Cmd) {}
