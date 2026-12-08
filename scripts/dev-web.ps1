# 启动控制台（开发模式）
#
# 用法：在仓库根目录执行
#   .\scripts\dev-web.ps1
#
# 前置：先启动 Hub（默认 127.0.0.1:8765），Vite 会把 /api 代理过去。

param(
    [switch]$InstallDependencies
)

$ErrorActionPreference = 'Stop'

$repoRoot = Split-Path -Parent $PSScriptRoot
$webRoot = Join-Path $repoRoot 'apps\web'

if (-not (Test-Path (Join-Path $webRoot 'node_modules'))) {
    $InstallDependencies = $true
}

Push-Location $webRoot
try {
    if ($InstallDependencies) {
        Write-Host "安装前端依赖..." -ForegroundColor Yellow
        & npm install
    }
    Write-Host "启动 Vite dev server（http://127.0.0.1:5173）" -ForegroundColor Green
    & npm run dev
} finally {
    Pop-Location
}
