param([string]$AsarPath = "D:\devhome\QwenWorkCN\1.3.2-26101704\resources\app.asar")
$bytes = [System.IO.File]::ReadAllBytes($AsarPath)

# asar 头：pickle 格式。offset 0: uint32 payloadSize(4), 4: uint32 headerStringSize 相关。
# 标准：bytes 0-3 = header pickle size; 8-11 = header json size; 12.. = json
$jsonLen = [BitConverter]::ToUInt32($bytes, 12)
Write-Output "json len: $jsonLen"
$json = [System.Text.Encoding]::ASCII.GetString($bytes, 16, [int]$jsonLen)
Write-Output "json starts: $($json.Substring(0, 100))"

# 数据区起点 = 16 + jsonLen（可能对齐 4）
$base = 16 + $jsonLen
if ($base % 4 -ne 0) { $base += 4 - ($base % 4) }
Write-Output "data base: $base"

$m = [regex]::Match($json, '"index-B7kZLj04\.js"\s*:\s*\{[^}]*?"offset"\s*:\s*"(\d+)"[^}]*?"size"\s*:\s*(\d+)')
if (-not $m.Success) {
  # 可能字段顺序不同
  $m = [regex]::Match($json, '"index-B7kZLj04\.js"\s*:\s*\{[^}]*?"size"\s*:\s*(\d+)[^}]*?"offset"\s*:\s*"(\d+)"')
  if ($m.Success) {
    $size = [long]$m.Groups[1].Value
    $offset = [long]$m.Groups[2].Value
  }
} else {
  $offset = [long]$m.Groups[1].Value
  $size = [long]$m.Groups[2].Value
}
if ($m.Success) {
  Write-Output "offset=$offset size=$size"
  $start = $base + $offset
  $chunkText = [System.Text.Encoding]::ASCII.GetString($bytes, [int]$start, [int]$size)
  [System.IO.File]::WriteAllText("e:\kuaipan\projects\workbuddy2api-panel\scripts\_chunk_index.js", $chunkText)
  Write-Output "extracted len $($chunkText.Length)"
} else {
  Write-Output "not found; dump header around 'index-B7k'"
  $i = $json.IndexOf("index-B7kZLj04")
  Write-Output $json.Substring([Math]::Max(0, $i - 100), 400)
}
