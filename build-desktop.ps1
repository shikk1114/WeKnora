# WeKnora Lite 桌面版构建脚本（Windows / wails v2）
#
# DuckDB：桌面端不链接 libduckdb_static.a（-tags 含 noduckdb）。bindings 的预编译库
# 由 MinGW-Builds GCC 14.2（posix-seh / emutls）产出，与本机 msys2 ucrt64 GCC 16.2
# （UCRT / 原生 TLS）在 CRT 与 TLS 模型上双重错配：cgo_shim 垫片只能骗过链接，
# 运行到 duckdb_open_ext 仍会 0xc0000005 崩溃。
# 官方 macOS 桌面包同样在 .env 写 WEKNORA_DISABLE_DUCKDB=1（见
# .github/workflows/release-lite.yml），桌面端数据分析统一走内存 sqlite 占位；
# 服务端构建（cmd/server）仍链接真 duckdb。若将来要试真引擎，再按需用
# -extldflags 注入 cgo_shim/emutls_compat.o（只能注入一次，勿走 CGO_LDFLAGS）。
#
# 用法：powershell -ExecutionPolicy Bypass -File build-desktop.ps1 [-NoInstaller] [-SkipFrontendBuild]
param(
    [switch]$NoInstaller,
    [switch]$SkipFrontendBuild
)
$ErrorActionPreference = 'Stop'

$Root     = Split-Path -Parent $MyInvocation.MyCommand.Path
# 构建机 C 工具链：桌面构建只需要能编纯 C/C++ 依赖（gojieba、mattn sqlite3），
# 不链接 libduckdb_static.a。优先 MSYS2 UCRT64，回退到独立 mingw64。
$MingwCandidates = @(
    'D:\Program Files (x86)\msys64\ucrt64\bin',
    "$env:USERPROFILE\toolchains\mingw64\bin"
)
$MingwBin = $MingwCandidates | Where-Object { Test-Path (Join-Path $_ 'gcc.exe') } | Select-Object -First 1
$NsisBin  = 'D:\Program Files (x86)\NSIS'
# 构建日志不再落仓库根（README 工作区规范：根目录不放日志），
# 统一进 _verify\_archive\logs-<yyyyMMdd>\，与批次日志同处。
$LogDir  = Join-Path $Root ("_verify\_archive\logs-" + (Get-Date).ToString('yyyyMMdd'))
if (-not (Test-Path -LiteralPath $LogDir)) { New-Item -ItemType Directory -Path $LogDir -Force | Out-Null }
$LogFile = Join-Path $LogDir 'build-desktop.log'

if (-not $MingwBin) { throw "未找到 GCC，已检查：$($MingwCandidates -join ' | ')" }
if (-not $NoInstaller -and -not (Test-Path "$NsisBin\makensis.exe")) { throw "未找到 makensis：$NsisBin" }

$env:PATH = "$MingwBin;$NsisBin;$env:PATH"
$env:CGO_ENABLED  = '1'
$env:CGO_CFLAGS   = '-Wno-deprecated-declarations'
Remove-Item Env:CGO_LDFLAGS -ErrorAction SilentlyContinue

# 桌面版靠内置后端以 ./web 提供 SPA（internal/router/static.go）。web/index.html
# 缺失时静态中间件不注册，窗口只会显示 {"error":"Unauthorized..."}。
#
# 2026-12-25 事故：旧逻辑是「web/index.html 不存在才把 dist 拷过去」，于是 web/
# 一旦生成就永久冻结。12-01 之后所有前端改动（本地文件夹入口、隐藏状态等）都
# 没进过桌面包，界面一直是 12-01 的版本；排查时又因为 exe 里能搜到后端字符串
# "datasource.local_folder" 而误判成「新前端已进包」。
# 现在改为每次打包都用 robocopy /MIR 增量镜像 dist -> web（相同文件会跳过，
# 重复执行代价只是几秒），并在打包前断言 web 里确实含本批 UI 标志。
$WebDir  = Join-Path $Root 'web'
$DistDir = Join-Path $Root 'frontend\dist'
if (-not (Test-Path "$DistDir\index.html")) {
    throw "缺少前端产物：请先在 frontend 目录执行 pnpm build（或 npm run build），生成 frontend\dist 后重试"
}
# 源码比 dist 新说明忘了 build 前端。此处比较时要排除 frontend\src\wailsjs：
# 那是 wails build 每次自动重写的绑定产物，算进来会让这条检查永远告警，
# 反而训练人忽略警告。默认自动补一次 pnpm build（打旧界面比多花 3 分钟更糟），
# 想省时间可以用 -SkipFrontendBuild。
$SrcNewest = (Get-ChildItem (Join-Path $Root 'frontend\src') -Recurse -File |
    Where-Object { $_.FullName -notmatch '\\wailsjs\\' } |
    Sort-Object LastWriteTime -Descending | Select-Object -First 1).LastWriteTime
$DistTime = (Get-Item "$DistDir\index.html").LastWriteTime
if ($SrcNewest -gt $DistTime.AddSeconds(60)) {
    if ($SkipFrontendBuild) {
        Write-Warning ('frontend\src 比 frontend\dist 新（src={0:yyyy-MM-dd HH:mm} dist={1:yyyy-MM-dd HH:mm}），' -f $SrcNewest, $DistTime)
        Write-Warning '已按 -SkipFrontendBuild 跳过前端构建，本次打包的界面是旧的'
    } else {
        Write-Host ('[0/4] frontend 源码比 dist 新（src={0:yyyy-MM-dd HH:mm} dist={1:yyyy-MM-dd HH:mm}），先 build 前端 ...' -f $SrcNewest, $DistTime)
        Push-Location (Join-Path $Root 'frontend')
        try {
            & pnpm build
            if ($LASTEXITCODE -ne 0) { throw 'pnpm build 失败：界面无法更新，已中止打包' }
        } finally {
            Pop-Location
        }
        $DistTime = (Get-Item "$DistDir\index.html").LastWriteTime
        Write-Host ('    dist 已更新：{0:yyyy-MM-dd HH:mm:ss}' -f $DistTime)
    }
}
Write-Host '[0/4] frontend\dist -> web (mirror) ...'
robocopy $DistDir $WebDir /MIR /NFL /NDL /NJH /NJS /R:1 /W:1 | Out-Null
if ($LASTEXITCODE -ge 8) { throw "同步前端产物到 web 失败（robocopy $LASTEXITCODE）" }

# 打包自检：web/assets 必须含本批 UI 标志。缺失说明前端副本过期，宁可中止
# 也不要打出一个"后端是新的、界面是旧的"包。
$UiMarker = 'datasource.local_folder'
if (-not (Select-String -Path "$WebDir\assets\*.js" -Pattern $UiMarker -List -ErrorAction SilentlyContinue)) {
    throw "打包自检失败：web/assets 未包含 UI 标志 `"$UiMarker`"，前端副本疑似过期，请先 pnpm build"
}
Write-Host ("    自检通过：web 含 UI 标志 {0}" -f $UiMarker)

# docreader 是 Python gRPC 服务，安装包必须自带解释器和依赖，否则换机器后
# 所有文档解析都会失败（DOCREADER_PARSE_FAILED）。这里把 venv 的基座解释器
# 与 site-packages 合成一个不依赖 pyvenv.cfg 的运行时目录，再与源码合并成
# dist\docreader-app，由 NSIS 原样铺到 $INSTDIR\docreader。
$RuntimeDir = Join-Path $Root 'dist\docreader-runtime'
$AppDir     = Join-Path $Root 'dist\docreader-app'
$VenvDir    = Join-Path $Root 'docreader\.venv'

Write-Host '[1/4] 组装 docreader 运行时 ...'
if (-not (Test-Path "$RuntimeDir\python\python.exe")) {
    if (-not (Test-Path $VenvDir)) { throw '缺少 docreader\.venv，无法组装文档解析运行时' }
    $HomeLine = (Get-Content (Join-Path $VenvDir 'pyvenv.cfg') | Where-Object { $_ -match '^\s*home\s*=' } | Select-Object -First 1)
    $BasePython = (($HomeLine -split '=', 2)[1]).Trim()
    if (-not (Test-Path (Join-Path $BasePython 'python.exe'))) {
        throw "venv 基座解释器不可用：$BasePython"
    }
    New-Item -ItemType Directory -Force -Path "$RuntimeDir\python" | Out-Null
    robocopy $BasePython "$RuntimeDir\python" /E /NFL /NDL /NJH /NJS /R:1 /W:1 | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "复制 Python 基座失败（robocopy $LASTEXITCODE）" }
    robocopy (Join-Path $VenvDir 'Lib\site-packages') "$RuntimeDir\python\Lib\site-packages" /E /NFL /NDL /NJH /NJS /R:1 /W:1 | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "复制 site-packages 失败（robocopy $LASTEXITCODE）" }
}
if (-not (Test-Path "$AppDir\main.py")) {
    if (Test-Path $AppDir) { Remove-Item $AppDir -Recurse -Force }
    New-Item -ItemType Directory -Force -Path $AppDir | Out-Null
}
# 源码每次打包都增量覆盖：此前只在 AppDir 缺失时才复制，导致副本长期停留在
# 旧解析逻辑（2026-12-24 就因此差点把不支持的 .doc 转换打进安装包）。
Write-Host '    同步 docreader 源码到打包目录 ...'
robocopy (Join-Path $Root 'docreader') $AppDir /E /NFL /NDL /NJH /NJS /R:1 /W:1 `
    /XD '.venv' '__pycache__' '.pytest_cache' 'htmlcov' /XF '*.pyc' '*.log' | Out-Null
if ($LASTEXITCODE -ge 8) { throw "复制 docreader 源码失败（robocopy $LASTEXITCODE）" }
if (-not (Test-Path "$AppDir\python\python.exe")) {
    robocopy "$RuntimeDir\python" "$AppDir\python" /E /NFL /NDL /NJH /NJS /R:1 /W:1 | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "合并运行时失败（robocopy $LASTEXITCODE）" }
}
$DrSize = (Get-ChildItem $AppDir -Recurse -File | Measure-Object Length -Sum).Sum / 1MB
Write-Host ("    docreader-app: {0:N0} MB" -f $DrSize)

# gojieba 无参构造会回退到编译期写死的模块缓存路径（构建机上的
# .../gojieba@v1.4.7/deps/cppjieba/dict），换一台机器必定 panic。
# internal/types/jieba_cgo.go 会优先查找 exe 同级的 dict/ 目录，因此词典
# 必须随包分发，不能依赖开发机的 GOMODCACHE。
Write-Host '[2/4] 复制 jieba 词典到 bin\dict ...'
$DictSrc = Join-Path $Root 'assets\jieba-dict'
$DictDst = Join-Path $Root 'cmd\desktop\build\bin\dict'
if (-not (Test-Path (Join-Path $DictSrc 'jieba.dict.utf8'))) { throw "缺少分词词典：$DictSrc" }
New-Item -ItemType Directory -Force -Path $DictDst | Out-Null
Copy-Item (Join-Path $DictSrc '*.utf8') $DictDst -Force
Write-Host ("    dict: {0} 个文件" -f (Get-ChildItem $DictDst -File).Count)

Write-Host '[3/4] wails build ...'
# -nosyncgomod：不让 wails 重写 go.mod / go.sum。
# -m：跳过编译前的 `go mod tidy`。这两项必须都要，否则 tidy 会删掉 1269 行 go.sum
# noduckdb：不链接 libduckdb_static.a，运行期由 duckdb_default_off.go 钉死占位引擎。
# -extldflags=-static：gojieba 是 C++ 代码；去掉 duckdb 后不再有 `-lstdc++ --static`
# 传递，exe 会动态依赖 libstdc++-6.dll / libgcc_s_seh-1.dll，干净机器双击报
# “找不到 libstdc++-6.dll”。全静态链接把这些运行时打进 exe（系统 UCRT DLL 仍动态）。
# 版本号注入（DK-6）：官方脚本走 scripts/get_version.sh ldflags，Windows 这条链一直没注入，
# 导致安装包不含 VERSION 文件 → handler.Version 默认 "unknown" → About 与 /api/v1/system/info
# 都显示 unknown（2026-12-30 B10 验收发现）。这里按同一口径（仓库根 VERSION + git 短提交号）
# 用 -X 注入，不改安装包内容、不引入开发机路径。
$VersionFile = Join-Path $Root 'VERSION'
$AppVersion = if (Test-Path $VersionFile) { (Get-Content -LiteralPath $VersionFile -Raw).Trim() } else { '' }
$AppCommit = ''
try { $AppCommit = (& git -C $Root rev-parse --short HEAD 2>$null | Select-Object -First 1).Trim() } catch { $AppCommit = '' }

# 构建身份牌（B11 小修）：BuildTime / GoVersion 与官方 scripts/get_version.sh 同口径。
# 之前只有 Version/CommitID 被注入，About 页三处显示 unknown，包比对只能靠 exe 哈希猜。
# 注意：-X 注入的值不能含空格——`go build -ldflags` 会按空格切分，
# 值里带空格会被切成多余参数并让链接失败。所以构建时间用紧凑 ISO（T/Z），
# Go 版本只取 `goX.Y.Z` 令牌；macOS 侧 scripts/get_version.sh 同步改成同格式。
$AppBuildTime = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
$AppGoVersion = 'unknown'
try {
    $goLine = (& go version 2>$null | Select-Object -First 1)
    if ($goLine -match 'go\d+(\.\d+)+') { $AppGoVersion = $Matches[0] }
} catch { $AppGoVersion = 'unknown' }

# 上游基线：UPSTREAM_BASE 记录"当前 dev/local 站在哪个官方 tag 上"，
# 与本项目自有版本号（VERSION）分开编，About 页两者并排显示。
# 格式固定为 vX.Y.Z+<官方短提交号>（不含空格，-X 注入才不会被拆开）。
$UpstreamFile = Join-Path $Root 'UPSTREAM_BASE'
$AppUpstreamBase = if (Test-Path $UpstreamFile) { (Get-Content -LiteralPath $UpstreamFile -Raw).Trim() } else { '' }

$LdFlags = '-extldflags=-static'
if ($AppVersion) {
    $LdFlags += " -X github.com/Tencent/WeKnora/internal/handler.Version=$AppVersion"
}
if ($AppCommit) {
    $LdFlags += " -X github.com/Tencent/WeKnora/internal/handler.CommitID=$AppCommit"
}
if ($AppBuildTime) {
    $LdFlags += " -X github.com/Tencent/WeKnora/internal/handler.BuildTime=$AppBuildTime"
}
if ($AppGoVersion) {
    $LdFlags += " -X github.com/Tencent/WeKnora/internal/handler.GoVersion=$AppGoVersion"
}
if ($AppUpstreamBase) {
    $LdFlags += " -X github.com/Tencent/WeKnora/internal/handler.UpstreamBase=$AppUpstreamBase"
}
Write-Host ("    version: {0} / commit: {1} / built: {2} / go: {3} / upstream: {4}" -f `
    ($(if ($AppVersion) { $AppVersion } else { '(未注入)' })), `
    ($(if ($AppCommit) { $AppCommit } else { '(未注入)' })), `
    $AppBuildTime, $AppGoVersion, `
    ($(if ($AppUpstreamBase) { $AppUpstreamBase } else { '(缺少 UPSTREAM_BASE)' })))

$WailsArgs = @('build', '-s', '-m', '-nosyncgomod', '-tags', 'desktop sqlite_fts5 noduckdb', '-platform', 'windows/amd64',
               '-ldflags', $LdFlags)
if (-not $NoInstaller) { $WailsArgs += '-nsis' }

Push-Location "$Root\cmd\desktop"
try {
    & wails @WailsArgs 2>&1 | Tee-Object -FilePath $LogFile
    if ($LASTEXITCODE -ne 0) { throw 'wails build 失败，详见 build-desktop.log' }
} finally {
    Pop-Location
}

Write-Host '[4/4] 产物（归档 + 哈希）...'
# 归档规则（2027-01-02 收口，避免"产物多份来源"）：
#   1. 安装包只留在 cmd\desktop\build\bin，不在别处留副本（README.md 工作区规范）；
#   2. 文件名由脚本生成 `WeKnora Lite-amd64-installer-<yyyyMMdd><a|b|c>.exe`，
#      当天已有同字母则顺延，禁止手工改名造成两套命名；
#   3. 哈希随构建打印，验收单只抄这里，不再靠事后手工算。
$BinDir = Join-Path $Root 'cmd\desktop\build\bin'
$DateTag = (Get-Date).ToString('yyyyMMdd')
$RawInstaller = Join-Path $BinDir 'WeKnora Lite-amd64-installer.exe'
if (Test-Path -LiteralPath $RawInstaller) {
    $letter = 'a'
    while (Test-Path -LiteralPath (Join-Path $BinDir ("WeKnora Lite-amd64-installer-{0}{1}.exe" -f $DateTag, $letter))) {
        $letter = [char]([int][char]$letter + 1)
    }
    $ArchiveName = "WeKnora Lite-amd64-installer-$DateTag$letter.exe"
    Move-Item -LiteralPath $RawInstaller -Destination (Join-Path $BinDir $ArchiveName)
    Write-Host ("    归档包: {0}" -f $ArchiveName)
}
Get-ChildItem -LiteralPath $BinDir -File -Filter '*.exe' | ForEach-Object {
    $h = (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash
    Write-Host ("    {0}  {1:N0} B / {2} MB  SHA256 {3}" -f $_.Name, $_.Length, [math]::Round($_.Length / 1MB, 1), $h)
}
