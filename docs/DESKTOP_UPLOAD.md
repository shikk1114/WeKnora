# 桌面版上传通道（UP-1 / UP-2 / UP-3）

本文记录 Windows 桌面版「上传文件 / 上传文件夹后落库 0 字节」缺陷的根因、修法、回退方式与官方修复后的退出路径。
对应总账：`45-桌面版问题总账-2026-12-26.md` 的 UP-1（P0）、UP-2（P1）、UP-3（P2）。

## 1. 症状

- 桌面版通过「上传文件」「上传文件夹」提交文档，界面显示的大小正常（例如 438 B、1.1 KB）。
- 后端 `knowledge` 记录 `file_size = 0`，`parse_status` 却推进到 `completed`（UP-2）。
- 0 字节文件的哈希相同，导致不同文件互相判定 `duplicate_file`（UP-3）。

同一个安装包下，Web 版（浏览器直接访问 `http://127.0.0.1:<port>`）与服务器版上传字节一致，均正常。

## 2. 根因

Windows 桌面壳由 Wails v2.12.0 提供，它用 `WebResourceRequested` 过滤器把页面请求接进 Go 侧资产服务：

- `internal/frontend/desktop/windows/frontend.go` 的 `processRequest`：先比 scheme（`:652`）、再比 host（`:655`），**不匹配直接 return，请求交回 WebView2 原生网络栈**；
- 只有 `wails.localhost` 的请求才走 `assets.ServeWebViewRequest`。

问题在于 **WebView2 在 `WebResourceRequested` 通道里读不到 multipart 正文**（`MicrosoftEdge/WebView2Feedback#2162`，2022-02 报出、至今未修）。页面发往 `wails.localhost` 的 POST，正文在到达 Go 侧时已经为空，于是 `c.FormFile` 拿到 0 字节；`client_ip` 恒为 `192.0.2.1` 也是这条通道的旁证。

而二开前的 `frontend/src/utils/api-base.ts` 的 `getApiBaseUrl()` 只返回 `import.meta.env.BASE_URL`，**从不读桌面壳注入的 `window.__WEKNORA_API_BASE__`**，所以页面上所有请求（含 multipart）都打在 `wails.localhost` 上。

实测对照（同一实例、同一 token）：

| 通道 | 发出字节 | 后端收到 |
| --- | --- | --- |
| 桌面 UI 走 `wails.localhost` | 438 / 1,117 | 0 |
| 无头 Edge 走 `wails.localhost` fetch | 1,000 | 1,000 |
| 无头 Edge 跨域直连 `127.0.0.1:<port>` | 4,096 | 4,096（`file_size` 校验通过） |
| Python 直连 API | 39,766 | 39,766 |

结论：直连回环地址的路径正文完整，缺陷出在传输层选择，而不是解析、存储或前端表单。

## 3. 修法（已实现）

1. `frontend/src/utils/api-base.ts`：新增 `resolveDesktopApiBase()`（读注入值，回落到 Wails 绑定 `GetAPIBaseURL()`；空结果不缓存）与 `resolveUploadUrl()`（只把相对地址改写为绝对地址）。
2. `frontend/src/utils/request.ts`：`postUpload` 改为 `async` 并 `await resolveUploadUrl(url)`。这是全仓 multipart 的唯一出口，知识文件 / 文件夹、录音转写、聊天临时附件、技能目录、沙箱技能上传一处生效。
3. `internal/handler/knowledge.go`：`file.Size == 0` 直接 400 拒收（UP-2），避免空文件被静默标成 `completed`。
4. 前端上传入口统一过滤 0 字节并提示「N 个空文件（0 字节）已跳过」（拖放、弹窗内再选两条路径都覆盖）。
5. 后端解析完成时若 `totalChunkChars == 0`，在 `knowledge.metadata` 打 `empty_content` / `empty_content_at` 标记（DT-5-②/FG-4），**不自动重扫**，等官方给出空正文判定口径后再决定动作。

设计取舍：只改 multipart 的 URL，不改普通 JSON 请求。普通请求留在相对路径上，OIDC / embed / Host 语义完全不变，改动面最小、可回退。

## 4. 回退开关

`%APPDATA%\WeKnora Lite\desktop-prefs.json` 增加：

```json
{ "upload_transport": "proxy" }
```

- 缺省 / 空 / 未知值 = `direct`（新路径）；仅当值为 `proxy`（大小写与空格不敏感）时走旧路径。
- 生效方式：改配置 + 重启应用，**不需要重新出包**。
- 桌面壳在 `OnDomReady` 注入 `window.__WEKNORA_UPLOAD_TRANSPORT__`，前端 `getDesktopUploadTransport()` 读到 `proxy` 时 `resolveUploadUrl()` 原样返回相对地址。

旧路径已知会丢正文，只在以下场景使用：新路径在某个自定义网络栈 / 代理环境下表现异常，需要先恢复到"能起界面"的状态排查。

## 5. 官方修复后的退出路径

判据（三条同时满足才算官方已修）：

1. 未打本补丁的标准 Wails 应用里，`<input type=file>` + axios 相对路径 POST 一个 **大于 1 KB** 的 multipart，后端收到字节与发出字节一致；
2. `wails.localhost` 通道下 `client_ip` 不再是 `192.0.2.1`，或 Wails / WebView2Feedback 明确给出正文可读的说明；
3. 新版 Wails 的 `processRequest` 对 multipart 有显式处理（读 body 后转发），或上游改为把 POST 交回原生网络栈。

满足后的退出步骤：

1. 删除 `resolveUploadUrl()` 的调用（`request.ts` 里 `postUpload` 恢复 `instance.post(url, ...)`）；
2. 删除 `cmd/desktop` 的 `GetDesktopUploadTransport` 绑定与 `__WEKNORA_UPLOAD_TRANSPORT__` 注入、`UploadTransport` 偏好项；
3. 保留 `api-base.ts` 中 `resolveDesktopApiBase()`——它修正的是"注入地址被忽略"，与 Wails 是否修 body 无关，留着不影响任何行为；
4. 保留 UP-2 的 0 字节拒收与空正文标记（对 Web 版与服务器版同样有价值）。

## 6. 平台支持

| 平台 / 形态 | 影响 | 依据 |
| --- | --- | --- |
| Windows 桌面版 | 确认受影响，已修 | 实测 0 字节 → 直连后 4,096 字节 |
| macOS 桌面版 | 机制同源，未实测 | `darwin/frontend.go` 用 `wails://wails/` + `StartCustomProtocolHandler`，正文经 `URLSchemeTaskRequestBodyBytes` 读；本机无 macOS 构建环境 |
| Linux 桌面版 | 机制同源，未实测 | 与 Windows 共用 `WebResourceRequested` 过滤器 |
| Web 版 | 不受影响 | 浏览器自身网络栈，Edge fetch / XHR 实测字节一致 |
| 服务器版 | 不受影响 | 无 Wails 壳，Python 直连 39,766 字节一致 |
| 本地目录数据源 | 不受影响 | 后端按磁盘路径读取，不经过上传通道 |

新路径对以上形态都安全：`resolveUploadUrl()` 在非桌面形态（没有 `window.__WEKNORA_API_BASE__`）下原样返回相对地址，行为与改动前一致。

## 7. 验收项

| 编号 | 验证内容 |
| --- | --- |
| AC-UP-1 | 桌面版「上传文件」上传 > 1 KB 文档，落库 `file_size` 与磁盘文件一致 |
| AC-UP-2 | 桌面版「上传文件夹」批量上传，逐个 `file_size` 一致、均能解析完成 |
| AC-UP-3 | 0 字节文件在确认弹窗阶段被跳过并提示数量；直接打 API 上传 0 字节返回 400 |
| AC-UP-4 | `desktop-prefs.json` 写 `upload_transport: "proxy"` 重启后回到旧路径（已知 0 字节，仅验证开关生效） |
| AC-UP-5 | 解析结果为空正文的文档 `metadata` 出现 `empty_content: true`，状态不被改写、不自动重扫 |
| AC-UP-6 | Web 版与服务器版上传不受影响（相对地址未被改写） |
