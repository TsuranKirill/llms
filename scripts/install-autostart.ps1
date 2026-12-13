$Root = Split-Path -Parent $PSScriptRoot
$Vbs  = Join-Path $PSScriptRoot "start-hidden.vbs"
$taskName = "LLMSWebPanel"

# Update VBS path dynamically if repository was moved
$vbsContent = "Set WshShell = CreateObject(""WScript.Shell"")`r`nWshShell.Run ""powershell.exe -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File """"$PSScriptRoot\start-llms.ps1"""" -FromScheduledTask"", 0, False`r`n"
[IO.File]::WriteAllText($Vbs, $vbsContent, [Text.Encoding]::ASCII)

$action   = New-ScheduledTaskAction -Execute "wscript.exe" -Argument "`"$Vbs`"" -WorkingDirectory $Root
$trigger  = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)

Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Settings $settings -Description "Starts LLMS web daemon (http://127.0.0.1:17840) on user logon" -Force | Out-Null
Write-Output "Scheduled task '$taskName' registered for $env:USERNAME (AtLogOn, hidden via wscript.exe)."

# Remove obsolete legacy HKCU Run autostart entries from vast.exe / quickpod.exe
$runKey = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Run"
foreach ($legacy in @("LLMS-vast", "LLMS-quickpod", "VastLLM")) {
    if (Get-ItemProperty -Path $runKey -Name $legacy -ErrorAction SilentlyContinue) {
        Remove-ItemProperty -Path $runKey -Name $legacy -ErrorAction SilentlyContinue
        Write-Output "Removed legacy autostart entry: $legacy"
    }
}
