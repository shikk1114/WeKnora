//go:build !windows

package main

import (
	"os"
	"os/exec"
)

// applyDocreaderHiddenWindow is a no-op outside Windows, where console windows
// do not exist and the child inherits the parent's stdio redirection.
func applyDocreaderHiddenWindow(cmd *exec.Cmd) {}

// attachDocreaderToJob is a no-op outside Windows: job objects are a Win32
// facility. macOS/Linux rely on the POSIX parent-death behaviour of the session
// leader instead.
func attachDocreaderToJob(p *os.Process) error { return nil }
