param(
    [switch]$FromScheduledTask,
    [switch]$Open,
    [string]$Addr = "127.0.0.1:17840"
)

$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent $PSScriptRoot
$Exe  = Join-Path $Root "llmsd.exe"
$LogDir = Join-Path $Root "logs"
New-Item -ItemType Directory -Force -Path $LogDir | Out-Null

if (-not (Test-Path $Exe)) {
    throw "llmsd.exe not found at $Exe"
}

$healthUrl = "http://$Addr/api/v1/health"
try {
    $resp = Invoke-RestMethod -Uri $healthUrl -TimeoutSec 2
    if ($resp.ok) {
        if (-not $FromScheduledTask) {
            Write-Output "llmsd already running (PID $($resp.pid)): http://$Addr"
        }
        if ($Open) { Start-Process "http://$Addr" }
        exit 0
    }
} catch {}

$outLog = Join-Path $LogDir "llmsd.out.log"
$errLog = Join-Path $LogDir "llmsd.err.log"
$argsList = @("--dir", $Root, "--addr", $Addr)
if ($Open) { $argsList += "--open" }

Start-Process -FilePath $Exe -ArgumentList $argsList -WorkingDirectory $Root -WindowStyle Hidden -RedirectStandardOutput $outLog -RedirectStandardError $errLog

for ($i = 0; $i -lt 30; $i++) {
    Start-Sleep -Milliseconds 200
    try {
        $resp = Invoke-RestMethod -Uri $healthUrl -TimeoutSec 2
        if ($resp.ok) {
            if (-not $FromScheduledTask) {
                Write-Output "llmsd started (PID $($resp.pid)): http://$Addr"
            }
            exit 0
        }
    } catch {}
}

throw "llmsd did not respond on $healthUrl within 6 seconds (check $errLog)"
