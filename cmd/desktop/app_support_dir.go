package main

import "path/filepath"

// desktopAppSupportDir 是三平台统一的业务数据根，与 files 目录同根。
// 不再按平台分叉：macOS 的 ~/Library/Application Support 只作为旧位置参与迁移。
//
// 独立成无 build tag 的文件：`wails build` 生成绑定时会以 `bindings` 标签编译本包
// （main.go 是 !bindings），密钥目录（key_dir.go）在两种构建里都要解析这个根，
// 函数跟着 main.go 走会让 bindings 编译报 undefined。
func desktopAppSupportDir(home string) string {
	return filepath.Join(home, ".weknora")
}
