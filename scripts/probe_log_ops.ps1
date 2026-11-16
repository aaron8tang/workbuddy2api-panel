param()
$c = Get-Content "C:\Users\aaron\AppData\Roaming\QwenWorkCN\logs\202611021202\main.log" -Raw -Encoding UTF8
# AuthManager 行枚举（除 OpenAPI request）——用 Split 逐行扫描避免 regex 回溯问题
$lines = $c -split "`r?`n"
$seen = @{}
foreach ($l in $lines) {
  $i = $l.IndexOf("[AuthManager]")
  if ($i -lt 0) { continue }
  $rest = $l.Substring($i + 13)
  if ($rest.StartsWith("OpenAPI request")) { continue }
  if ($rest.Length -gt 110) { $rest = $rest.Substring(0, 110) }
  if (-not $seen.ContainsKey($rest)) { $seen[$rest] = 0 }
  $seen[$rest]++
}
$i = 0
foreach ($k in ($seen.Keys | Sort-Object)) { Write-Output "$k ($($seen[$k]))"; $i++ }
Write-Output "== distinct: $i =="
