# 安装 Deploy/Ops Agent 为 Windows 服务（管理员 PowerShell）
#
# 用法：
#   .\install.ps1 -Roles "deploy,ops" -PanelUrl "http://panel.example:8081" `
#     -EnrollToken "<一次性注册令牌>" -BinaryPath "C:\temp\deploy-agent-windows-amd64.exe" `
#     [-ConfigPath "C:\temp\config.yaml"] [-WhitelistPaths "D:\geelato-agent\apps,D:\logs"]
#
# 不传 -ConfigPath 时按参数生成配置；启用 ops 时 WhitelistPaths 默认为 AppsRoot。

param(
    [string]$Roles = "deploy",
    [string]$PanelUrl = "",
    [string]$EnrollToken = "",
    [string]$BinaryPath = "",
    [string]$ConfigPath = "",
    [string]$InstallDir = "C:\Program Files\GeelatoAgent",
    [string]$ServiceName = "GeelatoAgent",
    [string]$DataDir = "C:\ProgramData\GeelatoAgent",
    [string]$AppsRoot = "C:\GeelatoAgent\apps",
    [string]$SecretsDir = "C:\GeelatoAgent\secrets",
    [string]$WhitelistPaths = ""
)

$ErrorActionPreference = "Stop"

function Write-Step($msg) { Write-Host "[安装] $msg" -ForegroundColor Green }

# 1. 管理员
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    Write-Error "请用管理员身份运行 PowerShell"
    exit 1
}

# 2. 参数与源文件
if (-not $BinaryPath) { Write-Error "缺少 -BinaryPath"; exit 1 }
if (-not (Test-Path $BinaryPath)) { Write-Error "找不到二进制: $BinaryPath"; exit 1 }
if (-not $ConfigPath -and -not $PanelUrl) { Write-Error "需要 -ConfigPath 或 -PanelUrl"; exit 1 }
if ($ConfigPath -and -not (Test-Path $ConfigPath)) { Write-Error "找不到配置: $ConfigPath"; exit 1 }

$roleList = @($Roles.ToLower() -split "," | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne "" } | Select-Object -Unique)
foreach ($r in $roleList) {
    if ($r -ne "deploy" -and $r -ne "ops") { Write-Error "Roles 只能是 deploy、ops 或 deploy,ops"; exit 1 }
}
if ($roleList.Count -eq 0) { $roleList = @("deploy") }
$hasOps = $roleList -contains "ops"
$hasDeploy = $roleList -contains "deploy"
if ($hasOps -and -not $WhitelistPaths) {
    $WhitelistPaths = $AppsRoot
    Write-Host "[WARN] 启用 ops 但未指定 -WhitelistPaths，默认只允许 $AppsRoot" -ForegroundColor Yellow
}

# 3. 目录
Write-Step "创建安装目录 $InstallDir"
$configDir = Join-Path $InstallDir "configs"
$logDir = Join-Path $InstallDir "logs"
New-Item -ItemType Directory -Force -Path $InstallDir, $configDir, $logDir, $DataDir, $SecretsDir | Out-Null
if ($hasDeploy) { New-Item -ItemType Directory -Force -Path $AppsRoot | Out-Null }

# 4. 安装二进制与配置
$exe = Join-Path $InstallDir "deploy-agent.exe"
Write-Step "安装二进制与配置"
Copy-Item $BinaryPath $exe -Force
$configFile = Join-Path $configDir "agent.yaml"
if ($ConfigPath) {
    Copy-Item $ConfigPath $configFile -Force
} else {
    $rolesYaml = "[" + ($roleList -join ", ") + "]"
    $configText = @"
panel:
  url: $PanelUrl
  enrollment_token: $EnrollToken

paths:
  data_dir: $($DataDir.Replace('\','/'))
  apps_root: $($AppsRoot.Replace('\','/'))
  secrets_dir: $($SecretsDir.Replace('\','/'))

agent:
  roles: $rolesYaml

runtime:
  heartbeat_interval_sec: 15
  claim_hold_sec: 25
  lease_ttl_sec: 60
  lease_renew_sec: 30
  job_timeout_sec: 600
  java_bin: java

logging:
  level: info
  file: $($logDir.Replace('\','/'))/agent.log
  max_size_mb: 50
  max_backups: 5
"@
    if ($hasOps) {
        $wl = ($WhitelistPaths -split "," | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne "" } | ForEach-Object { "      - " + $_.Replace('\','/') }) -join "`n"
        $configText += @"

ops:
  max_concurrent: 1
  approval_timeout_sec: 600
  poll_interval_sec: 2
  safety:
    dry_run_enabled: true
    whitelist_paths:
$wl
    blocked_patterns: ["rm -rf", "mkfs", "shutdown"]
    approval_risk_levels: [HIGH, CRITICAL]
    allowed_services: []
  llm:
    router: auto
    timeout_sec: 60
    cloud:
      provider: deepseek
      api_key: ""
      base_url: https://api.deepseek.com
      model: deepseek-chat
    local:
      base_url: http://127.0.0.1:11434
      model: qwen2.5-coder:14b
"@
    }
    [System.IO.File]::WriteAllText($configFile, $configText, [System.Text.UTF8Encoding]::new($false))
}

# 5. 重新创建服务
$existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($existing) {
    Write-Step "停止并删除已有服务 $ServiceName"
    Stop-Service $ServiceName -Force -ErrorAction SilentlyContinue
    sc.exe delete $ServiceName | Out-Null
    Start-Sleep -Seconds 2
}
$escaped = "`"$exe`" serve --config `"$configFile`""
Write-Step "注册 Windows 服务 $ServiceName"
sc.exe create $ServiceName binPath= $escaped start= auto | Out-Null
sc.exe description $ServiceName "Geelato Deploy/Ops Agent" | Out-Null
sc.exe failure $ServiceName reset= 86400 actions= restart/10000/restart/10000/restart/30000 | Out-Null

# 6. 启动
Write-Step "启动服务"
sc.exe start $ServiceName | Out-Null
Start-Sleep -Seconds 2
$svc = Get-Service -Name $ServiceName
Write-Host ""
Write-Host "安装完成，服务状态: $($svc.Status)" -ForegroundColor Cyan
Write-Host "职责: $($roleList -join ', ')"
Write-Host "配置: $configFile"
Write-Host "日志目录: $logDir"
if ($hasOps) {
    Write-Host "提示: 仅在 Agent 本机配置 LLM 凭证（GEELATO_AGENT_CLOUD_KEY 或 ops.llm.cloud.api_key）"
    Write-Host "      高危服务重启需先把服务名加入 ops.safety.allowed_services"
}
