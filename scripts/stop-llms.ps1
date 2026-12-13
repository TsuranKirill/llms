param(
    [switch]$Force
)

$Root = Split-Path -Parent $PSScriptRoot
$Cli  = Join-Path $Root "llms-cli.exe"
if (Test-Path $Cli) {
    $argsList = @("--dir", $Root, "stop")
    if ($Force) { $argsList += "--force" }
    & $Cli @argsList
    exit $LASTEXITCODE
}

$procs = Get-Process -Name "llmsd" -ErrorAction SilentlyContinue
if (-not $procs) {
    Write-Output "llmsd is not running."
    exit 0
}
$procs | Stop-Process -Force
Write-Output "llmsd stopped."
