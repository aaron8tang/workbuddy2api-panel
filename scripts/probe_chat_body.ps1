param([string]$AsarPath = "D:\devhome\QwenWorkCN\1.3.2-26101704\resources\app.asar")
$bytes = [System.IO.File]::ReadAllBytes($AsarPath)
$text = [System.Text.Encoding]::ASCII.GetString($bytes)

# "Model catalog unavailable" 是上游对 model_config 校验失败。
# 客户端主 chat（flash-cli）的请求体构造 —— 找 flash-cli runtime 里的请求代码
$cli = Get-ChildItem "D:\devhome\QwenWorkCN\1.3.2-26101704\resources\agent-sdk\components\flash-cli" -Recurse -Filter "*.js" -ErrorAction SilentlyContinue | Where-Object { $_.Length -gt 100000 } | Sort-Object Length -Descending | Select-Object -First 5
foreach ($f in $cli) { Write-Output "$($f.FullName.Replace('D:\devhome\QwenWorkCN\1.3.2-26101704\resources\agent-sdk\components\flash-cli\','')) ($($f.Length))" }
