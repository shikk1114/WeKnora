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
    Write-Host '[0/5] frontend\dist -> web ...'
    if (Test-Path $WebDir) { Remove-Item $WebDir -Recurse -Force }
    Copy-Item $DistDir $WebDir -Recurse
}

Write-Host '[1/5] 编译 emutls 兼容垫片 ...'
& "$MingwBin\gcc.exe" -c "$Root\cgo_shim\emutls_compat.S" -o "$Root\cgo_shim\emutls_compat.o"
if ($LASTEXITCODE -ne 0) { throw '垫片编译失败' }

# docreader 是 Python gRPC 服务，安装包必须自带解释器和依赖，否则换机器后
# 所有文档解析都会失败（DOCREADER_PARSE_FAILED）。这里把 venv 的基座解释器
# 与 site-packages 合成一个不依赖 pyvenv.cfg 的运行时目录，再与源码合并成
# dist\docreader-app，由 NSIS 原样铺到 $INSTDIR\docreader。
$RuntimeDir = Join-Path $Root 'dist\docreader-runtime'
$AppDir     = Join-Path $Root 'dist\docreader-app'
$VenvDir    = Join-Path $Root 'docreader\.venv'

Write-Host '[2/5] 组装 docreader 运行时 ...'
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
    Write-Host '    合并 docreader 源码与运行时 ...'
    if (Test-Path $AppDir) { Remove-Item $AppDir -Recurse -Force }
    robocopy (Join-Path $Root 'docreader') $AppDir /E /NFL /NDL /NJH /NJS /R:1 /W:1 `
        /XD '.venv' '__pycache__' '.pytest_cache' 'htmlcov' /XF '*.pyc' '*.log' | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "复制 docreader 源码失败（robocopy $LASTEXITCODE）" }
    robocopy "$RuntimeDir\python" "$AppDir\python" /E /NFL /NDL /NJH /NJS /R:1 /W:1 | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "合并运行时失败（robocopy $LASTEXITCODE）" }
}
$DrSize = (Get-ChildItem $AppDir -Recurse -File | Measure-Object Length -Sum).Sum / 1MB
Write-Host ("    docreader-app: {0:N0} MB" -f $DrSize)

# gojieba 无参构造会回退到编译期写死的模块缓存路径（构建机上的
# .../gojieba@v1.4.7/deps/cppjieba/dict），换一台机器必定 panic。
# internal/types/jieba_cgo.go 会优先查找 exe 同级的 dict/ 目录，因此词典
# 必须随包分发，不能依赖开发机的 GOMODCACHE。
Write-Host '[3/5] 复制 jieba 词典到 bin\dict ...'
$DictSrc = Join-Path $Root 'assets\jieba-dict'
$DictDst = Join-Path $Root 'cmd\desktop\build\bin\dict'
if (-not (Test-Path (Join-Path $DictSrc 'jieba.dict.utf8'))) { throw "缺少分词词典：$DictSrc" }
New-Item -ItemType Directory -Force -Path $DictDst | Out-Null
Copy-Item (Join-Path $DictSrc '*.utf8') $DictDst -Force
Write-Host ("    dict: {0} 个文件" -f (Get-ChildItem $DictDst -File).Count)

Write-Host '[4/5] wails build ...'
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

Write-Host '[5/5] 产物：'
Get-ChildItem "$Root\cmd\desktop\build\bin" -File |
    Select-Object Name, @{n = 'MB'; e = { [math]::Round($_.Length / 1MB, 1) } }, LastWriteTime |
    Format-Table -AutoSize
