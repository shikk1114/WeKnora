export function getApiBaseUrl(): string {
  // LocalHub plugin patch (2026-04-29): respect vite's BASE_URL so that
  // axios calls work at `/app/weknora/` (LocalHub reverse proxy). Without
  // this · axios hits `/api/v1/...` at LocalHub root · gets 404 "Cannot
  // POST". Strip trailing slash so axios doesn't produce `/app/weknora//api/v1/...`.
  // See: plugins/weknora/patches/api-base-baseurl.patch
  const base = (import.meta.env?.BASE_URL || '/').replace(/\/+$/, '');
  return base;
}

/**
 * 桌面壳（Wails）注入的回环 API 根路径，形如 `http://127.0.0.1:<port>/api/v1`。
 *
 * 由 cmd/desktop/main.go 的 OnDomReady 用 `window.__WEKNORA_API_BASE__` 写入；
 * web / 服务器形态没有这个值，返回空串。读取放在函数里而不是模块顶层，
 * 因为注入发生在 DOM ready，模块求值时还没写进来。
 */
export function getDesktopApiBaseUrl(): string {
  if (typeof window === 'undefined') return '';
  const injected = (window as { __WEKNORA_API_BASE__?: unknown }).__WEKNORA_API_BASE__;
  return typeof injected === 'string' ? injected.trim().replace(/\/+$/, '') : '';
}

/**
 * 上传走哪条通道：
 * - `direct`（默认）：multipart 直连内嵌 Gin 服务，绕开 Wails 资源服务；
 * - `proxy`：历史行为，经 `wails.localhost` 由 Wails 资源服务转发。
 *
 * 取值来自 desktop-prefs.json 的 `upload_transport`（缺省即 direct），
 * 由桌面壳注入。web 形态恒为 direct 且没有 base，等于不生效。
 * 回退说明见 docs/DESKTOP_UPLOAD.md。
 */
export function getDesktopUploadTransport(): 'direct' | 'proxy' {
  if (typeof window === 'undefined') return 'direct';
  const value = (window as { __WEKNORA_UPLOAD_TRANSPORT__?: unknown }).__WEKNORA_UPLOAD_TRANSPORT__;
  return value === 'proxy' ? 'proxy' : 'direct';
}

/** 内嵌 API 根路径自带的路径前缀，拼接时要避免重复。 */
const DESKTOP_API_PREFIX = '/api/v1';

let desktopBasePromise: Promise<string> | null = null;

/**
 * 解析内嵌服务地址：优先用注入值，其次问绑定 `GetAPIBaseURL()`（注入可能
 * 因为 webview 未就绪而失败）。绑定在后端起监听前会返回空串，所以空结果
 * 不缓存，留给下一次重试。
 */
export function resolveDesktopApiBase(): Promise<string> {
  const injected = getDesktopApiBaseUrl();
  if (injected) return Promise.resolve(injected);
  if (desktopBasePromise) return desktopBasePromise;

  const app = typeof window === 'undefined'
    ? undefined
    : (window as { go?: { main?: { App?: { GetAPIBaseURL?: () => Promise<string> } } } }).go?.main?.App;
  const binding = app?.GetAPIBaseURL;
  if (typeof binding !== 'function') {
    desktopBasePromise = Promise.resolve('');
    return desktopBasePromise;
  }

  const promise = Promise.resolve()
    .then(() => binding())
    .then((value: unknown) => (typeof value === 'string' ? value.trim().replace(/\/+$/, '') : ''))
    .catch(() => '');
  desktopBasePromise = promise;
  void promise.then((base) => {
    if (!base && desktopBasePromise === promise) desktopBasePromise = null;
  });
  return promise;
}

/**
 * 把 multipart 上传地址指向内嵌服务的真实端口。
 *
 * 为什么只改上传：Wails 把 `wails.localhost` 的请求交给 Go 侧资源服务
 * （wails v2.12.0 internal/frontend/desktop/windows/frontend.go:652-658
 * 只对 startURL 的 scheme+host 设拦截，其余直接放行给 WebView2），而
 * WebView2 在 WebResourceRequested 这一层会丢掉 multipart 请求体，后端
 * 收到 0 字节（MicrosoftEdge/WebView2Feedback#2162，2022-02 至今未修）。
 * 其余 JSON 请求走同一条代理没有问题，这里只动 multipart，避免影响
 * OIDC 回跳与 embed 来源校验所依赖的 Host 语义。
 *
 * 实测（2026-12-28）：以 `http://wails.localhost` 为源跨域直连
 * `127.0.0.1:<port>` 发 4096 字节 multipart，后端 `file_size=4096`；
 * 同一份文件经代理则落 0 字节。
 */
export async function resolveUploadUrl(url: string): Promise<string> {
  if (!url.startsWith('/')) return url;
  if (getDesktopUploadTransport() === 'proxy') return url;
  const base = await resolveDesktopApiBase();
  if (!base) return url;
  const path = url.startsWith(DESKTOP_API_PREFIX) ? url.slice(DESKTOP_API_PREFIX.length) : url;
  return `${base}${path}`;
}

/** 仅供测试：清掉地址缓存，让下一条用例从干净的注入/绑定状态开始。 */
export function resetDesktopApiBaseCache(): void {
  desktopBasePromise = null;
}
