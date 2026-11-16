param([string]$AsarPath = "D:\devhome\QwenWorkCN\1.3.2-26101704\resources\app.asar")
$bytes = [System.IO.File]::ReadAllBytes($AsarPath)
$text = [System.Text.Encoding]::ASCII.GetString($bytes)

# refreshDeviceToken 的实现体：搜 operation:"auth.refreshDeviceToken" 的调用处
$idx = $text.IndexOf('operation:"auth.refreshDeviceToken"', 100000000)
Write-Output "call idx: $idx"
if ($idx -ge 0) {
  $s = [Math]::Max(0, $idx - 1200)
  $len = [Math]::Min(2200, $text.Length - $s)
  Write-Output $text.Substring($s, $len).Replace("`n", " ")
}
