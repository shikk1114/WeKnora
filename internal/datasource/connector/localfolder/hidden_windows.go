//go:build windows

package localfolder

import (
	"syscall"
)

const (
	fileAttributeHidden = 0x00000002
	fileAttributeSystem = 0x00000004
	invalidFileAttrs    = 0xFFFFFFFF
)

// isHiddenAttr 报告文件是否带 Windows 的"隐藏"或"系统"属性。
// [local-folder] 二开：用户在资源管理器里看不到的东西，扫描时也不应该入库，
// 否则会莫名其妙多出 desktop.ini、回收站残留一类条目。
func isHiddenAttr(abs string) bool {
	p, err := syscall.UTF16PtrFromString(abs)
	if err != nil {
		return false
	}
	attrs, err := syscall.GetFileAttributes(p)
	if err != nil || attrs == invalidFileAttrs {
		return false
	}
	return attrs&(fileAttributeHidden|fileAttributeSystem) != 0
}
