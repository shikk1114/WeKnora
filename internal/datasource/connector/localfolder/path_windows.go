//go:build windows

package localfolder

import (
	"errors"
	"syscall"
)

// isPathTooLongErr 识别 Windows 的 ERROR_FILENAME_EXCED_RANGE（206）。
// 触发表明路径超过 MAX_PATH，且系统未开启长路径支持。
func isPathTooLongErr(err error) bool {
	return errors.Is(err, syscall.Errno(206))
}
