package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// applyDesktopLogPath 给没有终端窗口的打包形态钉一个默认日志文件。
//
// 问题：从开始菜单启动时进程没有 stdout 接收方，而官方 logger 只在 macOS
// .app 里回落 ~/Library/Logs；Windows/Linux 上 LOG_PATH 为空就直接丢日志。
// 结果是 logs/ 下只有 docreader.log，主程序一片空白——同步、解析、模型调用
// 出了什么都只能靠猜（DK-2）。
//
// 还有第二种更隐蔽的情况：安装包曾把开发机的 .env.lite 原样带进去，
// LOG_PATH=E:\workspace\...\logs\xxx.log。在用户机器上这既不是安装目录也不是
// 用户目录，openLogFile 会老老实实把那条开发机路径创建出来，日志写到一个
// 谁也想不到的位置。这里对"域外绝对路径"直接改写到安装目录。
func applyDesktopLogPath(configRoot string, hasConfigRoot bool) {
	if runtime.GOOS == "darwin" {
		// macOS 交给 logger.defaultMacAppLogPath，不重复接管。
		return
	}
	base := strings.TrimSpace(configRoot)
	if !hasConfigRoot || base == "" {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		base = filepath.Dir(exe)
	}
	defaultPath := filepath.Join(base, "logs", "app.log")

	raw := strings.TrimSpace(os.Getenv("LOG_PATH"))
	if raw == "" {
		_ = os.Setenv("LOG_PATH", defaultPath)
		return
	}
	if desktopLogPathAccepted(raw, base) {
		return
	}
	// logger 这时还没初始化，只能写 stderr；打包形态下 stderr 通常没有接收方
	// （从开始菜单启动时），所以这段提示多半看不到。要确认最终生效的路径，
	// 看 logs\app.log 是否在增长即可——logger 初始化后用的就是这个值。
	fmt.Fprintf(os.Stderr,
		"logger: LOG_PATH %q is outside the install/user dirs; using %s\n", raw, defaultPath)
	_ = os.Setenv("LOG_PATH", defaultPath)
}

// desktopLogPathAccepted 判断 LOG_PATH 是否可信：相对路径总是可以
// （以安装目录为 cwd 解析）；绝对路径必须落在安装目录或用户目录下。
func desktopLogPathAccepted(raw, installDir string) bool {
	if !filepath.IsAbs(raw) {
		return true
	}
	clean := filepath.Clean(raw)
	roots := []string{
		installDir,
		os.Getenv("USERPROFILE"),
		os.Getenv("APPDATA"),
		os.Getenv("LOCALAPPDATA"),
	}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(root), clean)
		if err != nil {
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
