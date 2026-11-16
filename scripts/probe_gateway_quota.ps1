param()
$verifier = ([guid]::NewGuid().ToString("N") + [guid]::NewGuid().ToString("N")).Substring(0, 64)
$sha = [System.Security.Cryptography.SHA256]::Create()
$challenge = [Convert]::ToBase64String($sha.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($verifier))).TrimEnd('=').Replace('+','-').Replace('/','_')
$nonce = [guid]::NewGuid().ToString()
$machine = [guid]::NewGuid().ToString()
$url = "https://gateway.qwenwork.cn/device/selectAccounts?challenge=$challenge&challenge_method=S256&nonce=$nonce&machine_id=$machine&client_id=e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb&redirect_uri=qwenwork-cn%3A%2F%2F"
# HttpWebRequest 会吃掉 Location？改用原始 TcpClient/HttpClient。用 .NET HttpClient + HttpCompletionOption
Add-Type -AssemblyName System.Net.Http
$client = New-Object System.Net.Http.HttpClient(new System.Net.Http.HttpClientHandler)
$client.Timeout = [TimeSpan]::FromSeconds(25)
# HandlerOptions: AllowAutoRedirect 默认 true——需要 false
$handler = New-Object System.Net.Http.HttpClientHandler
$handler.AllowAutoRedirect = $false
$client2 = New-Object System.Net.Http.HttpClient($handler)
$client2.Timeout = [TimeSpan]::FromSeconds(25)
$resp = $client2.GetAsync($url).Result
Write-Output "HTTP $([int]$resp.StatusCode)"
if ($resp.Headers.Location) { Write-Output "Location: $($resp.Headers.Location.ToString())" }
$tt = $resp.Headers.GetEnumerator()
while ($tt.MoveNext()) { $kv = $tt.Current; Write-Output "h $($kv.Key): $($kv.Value -join ', ')" }
