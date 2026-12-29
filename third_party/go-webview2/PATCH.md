# go-webview2 本地补丁说明（WeKnora 二开）

本目录是 `github.com/wailsapp/go-webview2` **v1.0.22** 的完整副本，仅修改
`pkg/edge/chromium.go` 中的 `Focus()`，通过根 `go.mod` 的 `replace` 生效。

## 为什么需要这个补丁

桌面端曾出现「点上传类文档 / 上传文件夹，或 Alt+Tab 切回窗口后，WeKnora Lite 直接
消失」的问题。取证结论（2026-12-28）：

- 崩溃时无 `panic` 日志、无 `Application Error` 事件、无 dump，`app.log` 戛然而止。
- 用 stderr 重定向复现后拿到调用栈：
  `main.main → wails.Run → Frontend.RunMainLoop → winc.generalWndProc →
  EventManager.Fire → Frontend.onFocus → Chromium.Focus → Chromium.errorCallback`
- stdout 打印 `[WebView2 Error] The parameter is incorrect.`（`E_INVALIDARG` / 87）。

即：窗口重新激活时 `controller.MoveFocus(COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)`
返回 `E_INVALIDARG`，`Chromium.Focus()` 把它交给 `errorCallback`，而
`errorCallback` 的实现是：

```go
func (e *Chromium) errorCallback(err error) {
	e.globalErrorCallback(err)
	os.Exit(1)          // 无条件退出，不 recover、不落 dump
}
```

焦点移交失败是**可重试的非致命事件**，不应该终止整个桌面进程。

## 改了什么

文件：`pkg/edge/chromium.go`，函数 `Focus()`。

```go
// 修改前
func (e *Chromium) Focus() {
	err := e.controller.MoveFocus(COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
	if err != nil {
		e.errorCallback(err)      // → os.Exit(1)
	}
}

// 修改后
func (e *Chromium) Focus() {
	if e.controller == nil || e.shuttingDown {   // 初始化早期 controller 可能为 nil
		return
	}
	if err := e.controller.MoveFocus(COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC); err != nil {
		logMoveFocusIgnored(err)  // 60 秒最多一条日志，累计计数
	}
}
```

新增两个包级变量与 `logMoveFocusIgnored`，日志前缀固定为
`[webview2] MoveFocus failed, focus hand-off skipped`，出现该行即说明补丁在生效
（原来这条路径会直接退出进程）。

**只改 `Focus()`，`errorCallback` 的全局语义保持不变**：`Embed`、`PutZoomFactor`、
`OpenDevToolsWindow` 等路径失败仍是 fail-fast。焦点是唯一「失败可自愈」的调用
（用户下一次点击页面会再次触发 `WM_SETFOCUS`），其余错误保持原样以免掩盖真问题。

## 上游状态（重要）

查证时间 2026-12-28：

| 版本 | `Focus()` 失败处理 |
|---|---|
| go-webview2 v1.0.22（当前依赖） | `errorCallback` → `os.Exit(1)` |
| go-webview2 v1.0.23（最新） | 代码完全相同，未修复 |
| wails v2.17.5（最新） | `onFocus` 仍是 `f.chromium.Focus()`，未修复 |

因此升级依赖无法解决本问题，只能本地补丁。

## 二进制说明

`webviewloader/{x64,arm64,x86}/WebView2Loader.dll` 由 `native_module_*.go` 的
`//go:embed` 引用，**必须随仓库提交**，否则编译失败。它们不是构建产物，
是上游模块的组成部分。

## 回退（临时撤下补丁）

1. 删除根 `go.mod` 末尾的 `replace github.com/wailsapp/go-webview2 => ./third_party/go-webview2`
2. 删除本目录
3. `go mod tidy`

即回到官方 v1.0.22 行为（会重新带上崩溃风险）。仅在需要验证「问题是否由本补丁引起」
时使用。

## 官方修复后的正式切换

**判据**（满足任一条即视为上游已修复）：

1. `go-webview2` 的 `Chromium.Focus()` 不再把 `MoveFocus` 的错误交给 `errorCallback`；或
2. `Chromium.errorCallback` 不再调用 `os.Exit(1)`。

**自检命令**（每次同步官方依赖前跑一遍，把 `v1.0.23` 换成目标版本）：

```powershell
$env:GOMODCACHE='E:\workspace\.cache\go-mod'
go mod download github.com/wailsapp/go-webview2@v1.0.23
$p = "$env:GOMODCACHE\github.com\wailsapp\go-webview2@v1.0.23\pkg\edge\chromium.go"
Select-String -Path $p -Pattern 'func \(e \*Chromium\) Focus|func \(e \*Chromium\) errorCallback' -Context 0,6
```

若输出里 `Focus()` 内部仍出现 `e.errorCallback(err)`，或 `errorCallback` 仍是
`os.Exit(1)`，说明**未修复，保留补丁**。

**切换步骤**（上游已修复时）：

1. 删除 `replace github.com/wailsapp/go-webview2 => ./third_party/go-webview2`
2. `go get github.com/wailsapp/go-webview2@<已修复版本>`（必要时连带升级 wails）
3. 删除 `third_party/go-webview2`
4. `go mod tidy`
5. 出包并重跑「验证清单」全部项，确认 `Focus()` 失败不再终止进程（此时应由官方实现保证）

切换后本文件保留在仓库历史中即可，不必继续维护。

## 升级上游时如何重打

1. 下载新的 go-webview2 版本替换本目录内容
2. 对照本文件重新修改 `Focus()`
3. 确认 `PATCH.md` 中「上游状态」表格是否已过时（若上游已修，直接删 replace）

## 验证清单

- [x] `go build github.com/wailsapp/go-webview2/pkg/edge` 通过
- [x] `go vet -tags "desktop sqlite_fts5 noduckdb" ./cmd/desktop/` 通过
- [ ] 真机：打开/关闭文件对话框 ×5 不退出
- [ ] 真机：上传类文档、上传文件夹各走通一次
- [ ] 真机：Alt+Tab 往返 ×10、点任务栏图标 ×5 不退出
- [ ] `app.log` 出现 `[webview2] MoveFocus failed, focus hand-off skipped`
