# WeKnora Lite 桌面版构建脚本（Windows / wails v2）
#
# 背景：预编译的 libduckdb_static.a 由旧 ABI 的 GCC 产出，仍引用 libstdc++ 的
# __emutls_v._ZSt11__once_call / __emutls_v._ZSt15__once_callable；而 GCC 15+ 的
# libstdc++ 已改用原生 TLS，不再导出这两个符号，链接会报 undefined reference。
# cgo_shim/emutls_compat.S 按 __emutls_object 布局补出弱符号定义，由 libgcc 的
# __emutls_get_address 负责真正的线程本地存储分配。
#
# 注意：垫片必须通过 -extldflags 注入（只出现一次）。若走 CGO_LDFLAGS，Go 会把
# 它追加到每个 cgo 包的链接参数里（本仓库 8 个包 = 8 次），导致重复定义冲突。
#
# 用法：powershell -ExecutionPolicy Bypass -File build-desktop.ps1 [-NoInstaller]
param(
    [switch]$NoInstaller
)
$ErrorActionPreference = 'Stop'

$Root     = Split-Path -Parent $MyInvocation.MyCommand.Path
$MingwBin = 'D:\Program Files (x86)\msys64\ucrt64\bin'
$NsisBin  = 'D:\Program Files (x86)\NSIS'
$LogFile  = Join-Path $Root 'build-desktop.log'

if (-not (Test-Path "$MingwBin\gcc.exe")) { throw "未找到 GCC：$MingwBin" }
if (-not $NoInstaller -and -not (Test-Path "$NsisBin\makensis.exe")) { throw "未找到 makensis：$NsisBin" }

$env:PATH = "$MingwBin;$NsisBin;$env:PATH"
$env:CGO_ENABLED  = '1'
$env:CGO_CFLAGS   = '-Wno-deprecated-declarations'
Remove-Item Env:CGO_LDFLAGS -ErrorAction SilentlyContinue

# 桌面版靠内置后端以 ./web 提供 SPA（internal/router/static.go）。web/index.html
# 缺失时静态中间件不注册，窗口只会显示 {"error":"Unauthorized..."}。
$WebDir  = Join-Path $Root 'web'
$DistDir = Join-Path $Root 'frontend\dist'
if (-not (Test-Path "$WebDir\index.html")) {
    if (-not (Test-Path "$DistDir\index.html")) {
        throw "缺少前端产物：请先在 frontend 目录执行 pnpm build（或 npm run build），生成 frontend\dist 后重试"
    }
    Write-Host '[0/4] frontend\dist -> web ...'
    if (Test-Path $WebDir) { Remove-Item $WebDir -Recurse -Force }
    Copy-Item $DistDir $WebDir -Recurse
}

Write-Host '[1/4] 编译 emutls 兼容垫片 ...'
& "$MingwBin\gcc.exe" -c "$Root\cgo_shim\emutls_compat.S" -o "$Root\cgo_shim\emutls_compat.o"
if ($LASTEXITCODE -ne 0) { throw '垫片编译失败' }

Write-Host '[3/4] wails build ...'
$Shim = ($Root -replace '\\', '/') + '/cgo_shim/emutls_compat.o'
# -nosyncgomod：不让 wails 重写 go.mod / go.sum。
# -m：跳过编译前的 `go mod tidy`。这两项必须都要，否则 tidy 会删掉 1269 行 go.sum
$WailsArgs = @('build', '-s', '-m', '-nosyncgomod', '-tags', 'desktop sqlite_fts5', '-platform', 'windows/amd64',
               '-ldflags', "-extldflags=$Shim")
if (-not $NoInstaller) { $WailsArgs += '-nsis' }

Push-Location "$Root\cmd\desktop"
try {
    & wails @WailsArgs 2>&1 | Tee-Object -FilePath $LogFile
    if ($LASTEXITCODE -ne 0) { throw 'wails build 失败，详见 build-desktop.log' }
} finally {
    Pop-Location
}

Write-Host '[4/4] 产物：'
Get-ChildItem "$Root\cmd\desktop\build\bin" -File |
    Select-Object Name, @{n = 'MB'; e = { [math]::Round($_.Length / 1MB, 1) } }, LastWriteTime |
    Format-Table -AutoSize
