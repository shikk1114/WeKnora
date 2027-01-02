package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
)

var (
	docreaderMu      sync.Mutex
	docreaderCmd     *exec.Cmd
	docreaderStarted bool
)

// docreaderVersion reports the version of the bundled parser for the About page.
//
// docreader/main.py can only read it from DOCREADER_VERSION (GetInfo would say
// "unknown" otherwise), and upstream keeps the number in docreader/pyproject.toml
// rather than exporting a file, so read it there and pass it to the child.
// Falls back to "unknown" instead of inventing a number: an About row we cannot
// verify is worse than one that says unknown.
func docreaderVersion(baseDir string) string {
	data, err := os.ReadFile(filepath.Join(baseDir, "docreader", "pyproject.toml"))
	if err != nil {
		return "unknown"
	}
	// pyproject.toml's [project] table declares `version = "x.y.z"`; match only
	// the bare `version` key so `requires-python` style keys do not interfere.
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.TrimSpace(key) != "version" {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return "unknown"
}

// docreaderAddr resolves the gRPC endpoint the backend talks to.
func docreaderAddr() string {
	addr := strings.TrimSpace(os.Getenv("DOCREADER_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:50051"
	}
	return addr
}

// docreaderListening reports whether something already accepts TCP there,
// so a user-managed docreader (or a previous instance) is reused rather than
// duplicated.
func docreaderListening(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 800*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// docreaderPythonCandidate lists the executables tried, in order: the bundled
// runtime shipped by the installer, the build-tree runtime, then the dev venv.
func docreaderPythonCandidate(baseDir string) (python string, mainPy string, ok bool) {
	mainPy = filepath.Join(baseDir, "docreader", "main.py")
	if _, err := os.Stat(mainPy); err != nil {
		return "", "", false
	}

	executable := "python3"
	if runtime.GOOS == "windows" {
		executable = "python.exe"
	}
	candidates := []string{
		// Windows ships a flat runtime directory; POSIX runtimes (the
		// python-build-standalone layout) keep the interpreter under bin/.
		filepath.Join(baseDir, "docreader", "python", executable),
		filepath.Join(baseDir, "docreader", "python", "bin", executable),
		filepath.Join(baseDir, "dist", "docreader-runtime", "python", executable),
	}
	if runtime.GOOS == "windows" {
		candidates = append(candidates, filepath.Join(baseDir, "docreader", ".venv", "Scripts", executable))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, mainPy, true
		}
	}
	return "", mainPy, false
}

// ensureDocreader starts the bundled document parser when nothing listens yet.
// Failure is non-fatal: the app still runs, only parsing is unavailable.
func ensureDocreader(baseDir string) {
	addr := docreaderAddr()
	if docreaderListening(addr) {
		logger.Infof(context.Background(), "docreader already listening on %s, reusing it", addr)
		return
	}

	python, _, ok := docreaderPythonCandidate(baseDir)
	if !ok {
		logger.Warnf(context.Background(), "docreader runtime not found under %s, parsing will fail", baseDir)
		return
	}

	logDir := filepath.Join(baseDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		logger.Warnf(context.Background(), "create docreader log dir: %v", err)
	}
	logFile, logErr := os.OpenFile(
		filepath.Join(logDir, "docreader.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND,
		0o644,
	)
	if logErr != nil {
		logger.Warnf(context.Background(), "open docreader log: %v", logErr)
	}

	cmd := exec.Command(python, "main.py")
	cmd.Dir = filepath.Join(baseDir, "docreader")
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+baseDir,
		"DOCREADER_VERSION="+docreaderVersion(baseDir),
	)
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	applyDocreaderHiddenWindow(cmd)

	docreaderMu.Lock()
	defer docreaderMu.Unlock()
	if docreaderCmd != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		logger.Warnf(context.Background(), "start docreader: %v", err)
		return
	}
	if err := attachDocreaderToJob(cmd.Process); err != nil {
		// Not fatal: stopDocreader() still covers a clean shutdown, only the
		// crash/force-kill path would leave an orphan behind.
		logger.Warnf(context.Background(), "attach docreader to job object: %v", err)
	}
	docreaderCmd = cmd
	docreaderStarted = true
	logger.Infof(context.Background(), "docreader starting (%s, pid %d)", python, cmd.Process.Pid)

	deadline := time.Now().Add(120 * time.Second)
	go func() {
		ready := false
		for time.Now().Before(deadline) {
			if docreaderListening(addr) {
				ready = true
				break
			}
			time.Sleep(time.Second)
		}
		if ready {
			logger.Infof(context.Background(), "docreader ready on %s", addr)
			return
		}
		logger.Warnf(context.Background(), "docreader did not listen on %s within 120s, see logs/docreader.log", addr)
	}()
}

// stopDocreader terminates the child we started, leaving user-managed
// instances untouched.
func stopDocreader() {
	docreaderMu.Lock()
	defer docreaderMu.Unlock()
	if !docreaderStarted || docreaderCmd == nil || docreaderCmd.Process == nil {
		return
	}
	if err := docreaderCmd.Process.Kill(); err != nil {
		logger.Warnf(context.Background(), "stop docreader: %v", err)
		return
	}
	logger.Infof(context.Background(), "docreader stopped")
	docreaderStarted = false
	docreaderCmd = nil
}

// docreaderStatus is a human-readable line for the startup banner.
func docreaderStatus() string {
	if docreaderListening(docreaderAddr()) {
		return fmt.Sprintf("listening on %s", docreaderAddr())
	}
	return "not listening"
}
