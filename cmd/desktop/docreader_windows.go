//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// applyDocreaderHiddenWindow keeps the bundled docreader console from flashing
// a window when the desktop app starts it.
func applyDocreaderHiddenWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

// docreaderJob holds the bundled parser in a job object that terminates its
// members once the last handle closes.
var docreaderJob windows.Handle

// attachDocreaderToJob binds a just-started child to a job configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
//
// The app normally stops docreader through defer stopDocreader(), but a crash,
// a force-kill from Task Manager, or a lost debugger session never runs defers
// and used to leave python holding port 50051. The job handle lives only in
// this process, so the kernel tears the child down whenever the app disappears,
// which lets the next launch bind 50051 itself instead of silently reusing a
// stale parser.
func attachDocreaderToJob(p *os.Process) error {
	if docreaderJob == 0 {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return err
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, err := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err != nil {
			windows.CloseHandle(job)
			return err
		}
		docreaderJob = job
	}

	handle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(p.Pid),
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)

	return windows.AssignProcessToJobObject(docreaderJob, handle)
}
