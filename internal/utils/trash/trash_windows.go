//go:build windows

package trash

import (
	"fmt"
	"syscall"
	"unsafe"
)

// SHFILEOPSTRUCTW 对应 shell32!SHFILEOPSTRUCTW。
type shFileOpStructW struct {
	hwnd            uintptr
	wFunc           uint32
	pFrom           *uint16 // double-null-terminated
	pTo             *uint16
	fFlags          uint16
	fAnyOperationsAborted int32
	hNameMappings   uintptr
	lpszProgressTitle *uint16
}

const (
	foDelete       = 0x0003
	fofAllowUndo   = 0x0040
	fofNoConfirmation = 0x0010
	fofSilent      = 0x0004
	fofNoErrorUI   = 0x0400
)

var (
	shell32Proc            = syscall.NewLazyDLL("shell32.dll")
	procSHFileOperationW   = shell32Proc.NewProc("SHFileOperationW")
)

// Move 把文件移入 Windows 回收站。
func Move(path string) error {
	if path == "" {
		return fmt.Errorf("empty path")
	}
	// SHFileOperationW 要求路径以双 NUL 结尾。
	utf16Path, err := syscall.UTF16FromString(path)
	if err != nil {
		return fmt.Errorf("encode path: %w", err)
	}
	utf16Path = append(utf16Path, 0)
	op := shFileOpStructW{
		wFunc:  foDelete,
		pFrom:  &utf16Path[0],
		fFlags: fofAllowUndo | fofNoConfirmation | fofSilent | fofNoErrorUI,
	}
	ret, _, _ := procSHFileOperationW.Call(uintptr(unsafe.Pointer(&op)))
	if ret != 0 {
		return fmt.Errorf("SHFileOperationW failed: code 0x%x", ret)
	}
	if op.fAnyOperationsAborted != 0 {
		return fmt.Errorf("moving file to recycle bin was aborted")
	}
	return nil
}
