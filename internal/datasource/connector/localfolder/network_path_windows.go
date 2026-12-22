//go:build windows

package localfolder

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

// isMappedNetworkDrive 判断盘符路径是否指向 DRIVE_REMOTE（NAS/SMB 映射盘）。
// 只识别 "X:\..." 形式；UNC 路径由 isNetworkPath 的字符串判断处理。
func isMappedNetworkDrive(p string) bool {
	vol := filepath.VolumeName(p)
	if len(vol) != 2 || vol[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(root) == windows.DRIVE_REMOTE
}
