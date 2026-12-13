$Root = Split-Path -Parent $PSScriptRoot
$Cli  = Join-Path $Root "llms-cli.exe"
$proc = Get-Process -Name "llmsd" -ErrorAction SilentlyContinue | Select-Object -First 1
if ($proc) {
    $ramMB = [math]::Round($proc.WorkingSet64 / 1MB, 1)
    Write-Output "Process:     llmsd.exe (PID $($proc.Id), RAM $ramMB MB)"
} else {
    Write-Output "Process:     llmsd.exe is NOT running"
}
if (Test-Path $Cli) {
    & $Cli --dir $Root status
}
