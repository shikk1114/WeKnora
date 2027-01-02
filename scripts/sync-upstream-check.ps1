<#
.SYNOPSIS
    同步官方前的分叉体检（二开必跑）。

.DESCRIPTION
    在 merge 官方 tag 之前，算出三件事并打印成一份报告：

      1. 本次官方改动集        = merge-base..<官方Tag> 的新增/修改/删除
      2. 我方改动集            = merge-base..HEAD      的新增/修改/删除
      3. 冲突预判              = 两边都动过的同一批文件（真正需要人判的双边融合点）

    规则来源：E:\workspace\WeKnora二开待办\50-自有版本与官方同步规范-2027-01-01.md
    纪律：**没跑过本脚本、没把报告贴进同步记录，不允许 merge 官方**（AGENTS.md §0）。

.PARAMETER Target
    要评估的官方 tag，例如 v0.9.3。

.PARAMETER Fetch
    先执行 `git fetch upstream --tags` 再评估（默认不 fetch，符合「fetch 与 merge 解耦」）。

.PARAMETER OutFile
    报告另存路径；不给则只打印到屏幕。

.EXAMPLE
    pwsh -File scripts\sync-upstream-check.ps1 -Target v0.9.4 -Fetch
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Target,
    [switch]$Fetch,
    [string]$OutFile,
    [string]$Repo = (Split-Path -Parent $PSScriptRoot),
    [string]$Git = 'D:\Program Files (x86)\Git\bin\git.exe'
)

$ErrorActionPreference = 'Stop'
$lines = New-Object System.Collections.Generic.List[string]
function Say([string]$text) {
    $lines.Add($text)
    Write-Host $text
}

if (-not (Test-Path -LiteralPath $Git)) {
    $found = Get-Command git -ErrorAction SilentlyContinue
    if ($found) { $Git = $found.Source } else { throw "找不到 git：$Git" }
}

function GitOut([string[]]$argv) {
    $out = & $Git -C $Repo @argv 2>&1
    if ($LASTEXITCODE -ne 0) { throw "git $($argv -join ' ') 失败：$out" }
    return @($out)
}

if (-not (Test-Path -LiteralPath (Join-Path $Repo '.git'))) {
    throw "不是 git 仓库：$Repo（用 -Repo 指定仓库根目录）"
}
$branch = (GitOut @('rev-parse', '--abbrev-ref', 'HEAD') | Select-Object -First 1)

Say "# 同步官方体检报告"
Say ""
Say "- 生成时间：$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')"
Say "- 仓库：$Repo"
Say "- 当前分支：$branch（HEAD $(GitOut @('rev-parse','--short','HEAD') | Select-Object -First 1)）"
Say "- 目标官方 tag：$Target"

if ($Fetch) {
    Say ""
    Say "（执行 git fetch upstream --tags）"
    & $Git -C $Repo fetch upstream --tags 2>&1 | ForEach-Object { Say "  $_" }
}

# 目标 tag 必须存在，否则先告知（不替用户猜）
$null = GitOut @('rev-parse', '--verify', "$Target^{commit}")
$mb = (GitOut @('merge-base', 'HEAD', $Target) | Select-Object -First 1)
$mbShort = (GitOut @('rev-parse', '--short', $mb) | Select-Object -First 1)
Say "- 共同祖先：$mbShort（以下两个集合都以它为基准）"

function Set-Of([string]$range, [string]$filter) {
    $argv = @('diff', '--name-only', "--diff-filter=$filter", $range)
    return @(GitOut $argv | Where-Object { $_ -and $_.Trim() -ne '' })
}

$upM = Set-Of "$mb..$Target" 'M'
$upA = Set-Of "$mb..$Target" 'A'
$upD = Set-Of "$mb..$Target" 'D'
$myM = Set-Of "$mb..HEAD" 'M'
$myA = Set-Of "$mb..HEAD" 'A'
$myD = Set-Of "$mb..HEAD" 'D'

Say ""
Say "## 1. 本次官方改动（$mbShort..$Target）"
Say ""
Say "| 类型 | 数量 |"
Say "| --- | --- |"
Say "| 修改 | $($upM.Count) |"
Say "| 新增 | $($upA.Count) |"
Say "| 删除 | $($upD.Count) |"

Say ""
Say "## 2. 我方分叉（$mbShort..HEAD）"
Say ""
Say "| 类型 | 数量 | 备注 |"
Say "| --- | --- | --- |"
Say "| 修改官方文件 | $($myM.Count) | 会和官方撞车 |"
Say "| 新增自有文件 | $($myA.Count) | 不会冲突 |"
Say "| 删除官方文件 | $($myD.Count) | 需要人工确认 |"

# 冲突预判：两边都改过 / 都新增同名 / 一边删一边改
function To-Set($items) {
    $h = @{}
    foreach ($i in $items) { if ($i) { $h[$i] = $true } }
    return $h
}
$hUpM = To-Set $upM
$hUpA = To-Set $upA
$hUpD = To-Set $upD
$hMyM = To-Set $myM
$hMyA = To-Set $myA

$confModify = @($myM | Where-Object { $hUpM.ContainsKey($_) })
$confAdd    = @($myA | Where-Object { $hUpA.ContainsKey($_) })
$confDelMod = @($myD | Where-Object { $hUpM.ContainsKey($_) })
$confModDel = @($myM | Where-Object { $hUpD.ContainsKey($_) })
$conflicts  = @($confModify + $confAdd + $confDelMod + $confModDel | Sort-Object -Unique)

Say ""
Say "## 3. 冲突预判（必须人工双边融合的文件）"
Say ""
if ($conflicts.Count -eq 0) {
    Say "✅ 无重叠：官方本次没有碰过我们改过的文件，可直接 merge。"
} else {
    Say "⚠️ 共 **$($conflicts.Count)** 个文件两边都动过："
    Say ""
    Say "| 文件 | 类型 |"
    Say "| --- | --- |"
    foreach ($f in $confModify)  { Say "| ``$f`` | 双方都改 |" }
    foreach ($f in $confAdd)     { Say "| ``$f`` | 双方新增同名 |" }
    foreach ($f in $confDelMod)  { Say "| ``$f`` | 我方删除 / 官方修改 |" }
    foreach ($f in $confModDel)  { Say "| ``$f`` | 我方修改 / 官方删除 |" }
    Say ""
    Say "处理口径（39- 规范）：**双边融合**，保留二开能力（`[local-folder]` / `[二开]` 注释处尤其注意），不得整段选边。"
}

Say ""
Say "## 4. 我方改动里最容易被官方继续追改的文件（Top 15，按改动行数）"
Say ""
$churn = & $Git -C $Repo diff --numstat "$mb..HEAD" -- @($myM) 2>$null
$ranked = $churn | ForEach-Object {
    $p = $_ -split "`t"
    if ($p.Count -ge 3) {
        [pscustomobject]@{ Added = [int]$p[0]; Deleted = [int]$p[1]; File = $p[2] }
    }
} | Sort-Object -Property @{ Expression = { $_.Added + $_.Deleted }; Descending = $true } | Select-Object -First 15
foreach ($r in $ranked) {
    $mark = if ($conflicts -contains $r.File) { ' ⚠️' } else { '' }
    Say ("- ``{0}`` +{1}/-{2}{3}" -f $r.File, $r.Added, $r.Deleted, $mark)
}

Say ""
Say "## 5. 结论"
Say ""
if ($conflicts.Count -eq 0) {
    Say "- 结论：**可以直接 merge**；merge 后仍要跑桌面构建 + 本批相关单测 + 真机一轮。"
} elseif ($conflicts.Count -le 10) {
    Say "- 结论：**可以 merge，但 $($conflicts.Count) 个重叠文件必须逐个双边融合**；融合后先编译，再谈验收。"
} else {
    Say "- 结论：**重叠 $($conflicts.Count) 个，属大改动**。建议先出评估再动手：能等就等下一个官方 tag，不追改。"
}
Say "- 登记：把本报告贴进同步记录（`45-` 决策记录一节），写明「官方 tag / 重叠文件数 / 融合结论 / 验证方式」。"
Say "- 提醒：本报告只做静态对比，不代表 merge 一定能无冲突通过；以实际 `git merge` 结果为准。"

if ($OutFile) {
    $dir = Split-Path -Parent $OutFile
    if ($dir -and -not (Test-Path -LiteralPath $dir)) { New-Item -ItemType Directory -Path $dir | Out-Null }
    $lines | Set-Content -LiteralPath $OutFile -Encoding utf8
    Write-Host ""
    Write-Host "报告已写入：$OutFile"
}

if ($conflicts.Count -gt 0) { exit 10 } else { exit 0 }



