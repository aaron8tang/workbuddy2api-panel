param([string]$AsarPath = "D:\devhome\QwenWorkCN\1.3.2-26101704\resources\app.asar")
$bytes = [System.IO.File]::ReadAllBytes($AsarPath)
$text = [System.Text.Encoding]::ASCII.GetString($bytes)

# 客户端运行日志更直接：查本机千问办公 userData 日志（.qoderworkcn / AppData）
Write-Output "=== find qwenwork user data dirs ==="
$candidates = @(
  "$env:APPDATA\QwenWorkCN",
  "$env:APPDATA\qwen-work-cn",
  "$env:APPDATA\QoderWork CN",
  "$env:USERPROFILE\.qoderworkcn",
  "$env:USERPROFILE\.qwenworkcn",
  "$env:LOCALAPPDATA\QwenWorkCN"
)
foreach ($c in $candidates) {
  if (Test-Path $c) { Write-Output "EXISTS: $c"; Get-ChildItem $c -Depth 1 -ErrorAction SilentlyContinue | Select-Object -First 25 -ExpandProperty FullName | Write-Output }
  else { Write-Output "no: $c" }
}
