package main

import (
	"os"
	"strings"
)

// desktopSSRFWhitelistDefaults 是桌面形态默认放行的本机回环地址。
// 用户要在「模型管理 → 服务商=自定义模型」里填 http://127.0.0.1:11434 这类
// 本机推理服务，官方 SSRF 校验会以 hostname is restricted 拒绝；Ollama 走的是
// 专用通道所以不受影响，自定义模型没有这层豁免。
const desktopSSRFWhitelistDefaults = "127.0.0.1,localhost,::1"

// applyDesktopSSRFDefaults 在用户没有自己配置时补一份 loopback 白名单。
//
// 只做"为空才填"，不追加、不覆盖：用户显式写了 SSRF_WHITELIST_EXTRA 就完全
// 按他的来（可能故意收紧）。必须在 container.BuildContainer 之前调用——白名单
// 在 utils 里是 sync.Once 缓存，晚于第一次校验就再也没有生效机会。
func applyDesktopSSRFDefaults() {
	if strings.TrimSpace(os.Getenv("SSRF_WHITELIST_EXTRA")) != "" {
		return
	}
	_ = os.Setenv("SSRF_WHITELIST_EXTRA", desktopSSRFWhitelistDefaults)
}
