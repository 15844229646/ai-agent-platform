# 完整验收脚本：第一阶段
#
# 用法：在仓库根目录执行
#   .\scripts\verify-phase1.ps1
#
# 全部命令真实执行，任何一步失败即停止并返回非零退出码。
# 不打印「假设通过」之类的结论：结果来自命令本身的输出。

$ErrorActionPreference = 'Stop'

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot

$stepIndex = 0
function Step([string]$name) {
    $script:stepIndex++
    Write-Host ""
    Write-Host ("[{0}] {1}" -f $script:stepIndex, $name) -ForegroundColor Cyan
}

function Assert-LastExitCode([string]$stepName) {
    if ($LASTEXITCODE -ne 0) {
        Write-Host "FAILED: $stepName (exit $LASTEXITCODE)" -ForegroundColor Red
        Pop-Location
        exit $LASTEXITCODE
    }
    Write-Host "OK: $stepName" -ForegroundColor Green
}

try {
    Step 'go build ./...'
    & go build ./...
    Assert-LastExitCode 'go build'

    Step 'go vet ./...'
    & go vet ./...
    Assert-LastExitCode 'go vet'

    Step 'go test ./...'
    & go test ./...
    Assert-LastExitCode 'go test'

    Step 'gofmt 检查（不允许有未格式化文件）'
    $unformatted = & gofmt -l .
    if ($unformatted -ne $null -and $unformatted -ne '') {
        Write-Host "以下文件未格式化：" -ForegroundColor Red
        $unformatted | ForEach-Object { Write-Host "  $_" }
        Pop-Location
        exit 1
    }
    Write-Host 'OK: gofmt' -ForegroundColor Green

    Step '前端类型检查'
    Push-Location 'apps\web'
    & npm run type-check
    Assert-LastExitCode 'vue-tsc'
    Pop-Location

    Step '前端构建'
    Push-Location 'apps\web'
    & npm run build
    Assert-LastExitCode 'vite build'
    Pop-Location

    Write-Host ""
    Write-Host '全部检查通过。' -ForegroundColor Green
    Write-Host '接下来手工验证：' -ForegroundColor Yellow
    Write-Host '  1) .\scripts\dev-hub.ps1'
    Write-Host '  2) curl http://127.0.0.1:8765/healthz'
    Write-Host '  3) .\scripts\dev-web.ps1'
} finally {
    Pop-Location
}
