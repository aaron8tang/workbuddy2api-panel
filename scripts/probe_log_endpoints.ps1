param()
$c = Get-Content "C:\Users\aaron\AppData\Roaming\QwenWorkCN\logs\202611021202\main.log" -Raw -Encoding UTF8

# 1) account-context 的完整 URL（有没有 include 参数、挂哪个域）
$ms = [regex]::Matches($c, 'https://gateway\.qwenwork\.cn/api/v1/adapter/user/account-context[^\s"\\]{0,120}')
$seen = @{}
foreach ($m in $ms) { $u = $m.Value; if (-not $seen.ContainsKey($u)) { $seen[$u] = 0 }; $seen[$u]++ }
foreach ($k in $seen.Keys) { Write-Output "$k ($($seen[$k]))" }

Write-Output ""
Write-Output "=== account-context 附近上下文（第一条） ==="
$idx = $c.IndexOf("/api/v1/adapter/user/account-context")
if ($idx -ge 0) { Write-Output $c.Substring([Math]::Max(0, $idx - 300), 600).Replace("`n", " ") }

Write-Output ""
Write-Output "=== wallets 上下文（积分相关？） ==="
$idx2 = $c.IndexOf("/api/v1/adapter/user/wallets")
if ($idx2 -ge 0) { Write-Output $c.Substring([Math]::Max(0, $idx2 - 300), 600).Replace("`n", " ") }
