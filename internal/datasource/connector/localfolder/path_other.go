//go:build !windows

package localfolder

// 非 Windows 平台没有 MAX_PATH 这类硬限制，长路径错误按普通不可读处理。
func isPathTooLongErr(error) bool { return false }
