# 启动 Hub（开发模式）
#
# 用法：在仓库根目录执行
#   .\scripts\dev-hub.ps1
#   .\scripts\dev-hub.ps1 -ListenAddr 127.0.0.1:18765 -DataDir .\data-alt
#
# 说明：脚本只做「准备配置 + 启动进程」，不修改任何已存在的 configs/hub.json。

param(
    [string]$ListenAddr = "",
    [string]$DataDir = "",
    [string]$ConfigPath = ""
)

$ErrorActionPreference = 'Stop'

$repoRoot = Split-Path -Parent $PSScriptRoot
$configFile = if ($ConfigPath -ne "") { $ConfigPath } else { Join-Path $repoRoot 'configs\hub.json' }
$exampleFile = Join-Path $repoRoot 'configs\hub.example.json'

if (-not (Test-Path $configFile)) {
    if (-not (Test-Path $exampleFile)) {
        throw "缺少配置模板：$exampleFile"
    }
    Copy-Item $exampleFile $configFile
    Write-Host "已从模板创建配置：$configFile" -ForegroundColor Yellow
    Write-Host "请先编辑 allowed_roots 填入授权的项目根目录，然后重新执行本脚本。" -ForegroundColor Yellow
    exit 0
}

$envArgs = @('-config', $configFile)
if ($ListenAddr -ne "") {
    $env:HUB_LISTEN_ADDR = $ListenAddr
    Write-Host "覆盖监听地址：$ListenAddr" -ForegroundColor Cyan
}
if ($DataDir -ne "") {
    $env:HUB_DATA_DIR = $DataDir
    Write-Host "覆盖数据目录：$DataDir" -ForegroundColor Cyan
}

Push-Location $repoRoot
try {
    Write-Host "启动 Hub：go run .\services\hub\cmd\hub $($envArgs -join ' ')" -ForegroundColor Green
    & go run .\services\hub\cmd\hub @envArgs
} finally {
    Pop-Location
}
