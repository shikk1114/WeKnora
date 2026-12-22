//go:build !windows

package localfolder

// isMappedNetworkDrive 在非 Windows 平台没有映射盘概念。
func isMappedNetworkDrive(string) bool { return false }
