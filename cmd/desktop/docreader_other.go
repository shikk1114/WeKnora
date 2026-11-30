//go:build !windows

package main

import (
	"os"
	"os/exec"
)

// applyDocreaderHiddenWindow is a no-op outside Windows, where the desktop
// binary does not start docreader itself.
func applyDocreaderHiddenWindow(cmd *exec.Cmd) {}

// attachDocreaderToJob is a no-op outside Windows: the bundled runtime is a
// Windows-only packaging concern, and macOS/Linux bundles ship their own
// launcher.
func attachDocreaderToJob(p *os.Process) error { return nil }
