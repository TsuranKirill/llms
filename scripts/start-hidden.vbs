Set WshShell = CreateObject("WScript.Shell")
WshShell.Run "powershell.exe -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File ""C:\Users\tsuran\Desktop\LLMS\scripts\start-llms.ps1"" -FromScheduledTask", 0, False
