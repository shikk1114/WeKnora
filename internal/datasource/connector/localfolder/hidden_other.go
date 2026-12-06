//go:build !windows

package localfolder

// isHiddenAttr 在非 Windows 平台没有"隐藏属性"这一概念，
// 点开头文件已在遍历时统一跳过。
func isHiddenAttr(string) bool { return false }
