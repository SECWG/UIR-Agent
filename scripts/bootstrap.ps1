param(
  [Parameter(Mandatory=$true)][Alias('s')][string]$Server,
  [Alias('Token','t')][string]$JoinToken = '', [switch]$ReadJoinToken,
  [string]$Proxy = '', [string]$DataDir = '', [string]$DownloadDir = './uir-agent', [string]$Checksums = '',
  [switch]$Foreground
)
$ErrorActionPreference = 'Stop'
Import-Module (Join-Path $PSHOME 'Modules/Microsoft.PowerShell.Utility') -ErrorAction Stop
if ($ReadJoinToken) { $JoinToken = [Console]::ReadLine() }
if ($JoinToken -cnotmatch '^(?:[A-Za-z0-9]{16}|[A-Za-z0-9_-]{43})$') { throw 'Invalid join code. Generate a new connection command.' }
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) { throw 'Use this installer on Windows' }
$Server = $Server.TrimEnd('/')
$uri = [Uri]$Server
if (-not $uri.IsAbsoluteUri -or $uri.Scheme -notin @('http','https') -or $uri.UserInfo -or $uri.Query -or $uri.Fragment -or $uri.AbsolutePath -ne '/') { throw 'Provide -Server with an HTTP or HTTPS origin' }
$architecture = $env:PROCESSOR_ARCHITEW6432
if (-not $architecture) { $architecture = [Environment]::GetEnvironmentVariable('PROCESSOR_ARCHITECTURE', 'Machine') }
if (-not $architecture) { $architecture = $env:PROCESSOR_ARCHITECTURE }
$arch = switch ($architecture) { 'AMD64' {'amd64'} 'X64' {'amd64'} 'ARM64' {'arm64'} 'X86' {'386'} default { throw 'Unsupported architecture. Use Download enrollment to select a matching Agent.' } }
$expected = ''
if ($Checksums) {
  $entry = [regex]::Match($Checksums, "(?:^|,)windows-$arch=([0-9a-f]{64})(?:,|$)")
  if (-not $entry.Success) { throw 'No verified Agent program matches this host. Generate a new connection command.' }
  $expected = $entry.Groups[1].Value
}
function Get-DownloadFailure([string]$Status, [string]$Code) {
  $reasons = @{
    JOIN_AUTH_FAILED = 'Connection code is invalid or belongs to another platform.'
    JOIN_CODE_EXPIRED = 'Connection code expired.'
    JOIN_CODE_REVOKED = 'Connection code was disabled.'
    JOIN_CODE_DELETED = 'Connection code was deleted or cleared.'
    JOIN_CODE_EXHAUSTED = 'Connection code has reached its device limit.'
  }
  if ($reasons.ContainsKey($Code)) { return "Download failed (HTTP $Status, $Code): $($reasons[$Code]) Agent was not started. Generate a new connection command." }
  if ($Status -eq '404') { return "No Agent program published for windows/$arch. Upload it in Agent management, then retry. Agent was not started." }
  return "Download failed: HTTP $Status. Agent was not started. Check the platform address and connection code, then retry."
}
$parent = [IO.Directory]::CreateDirectory($DownloadDir).FullName
$temp = Join-Path $parent ('.download-' + [Guid]::NewGuid().ToString('N'))
$headers = $temp + '.headers'
$url = "$Server/agent/releases/uir-agent-win-$arch.exe"
try {
  if ($Proxy) {
    $status = ('header = "Authorization: Bearer ' + $JoinToken + '"') | & curl.exe -qkfsS --config - --connect-timeout 20 --max-time 300 --proxy $Proxy -D $headers -o $temp -w '%{http_code}' $url
    if ($LASTEXITCODE -ne 0 -or $status -ne '200') {
      $code = ''
      if ([IO.File]::Exists($headers)) {
        foreach ($line in [IO.File]::ReadAllLines($headers)) {
          if ($line -match '^X-UIR-Error-Code:\s*([A-Z_]+)\s*$') { $code = $Matches[1] }
        }
      }
      throw (Get-DownloadFailure $status $code)
    }
  } else {
    $request = New-Object -ComObject WinHttp.WinHttpRequest.5.1
    try {
      $request.Open('GET', $url, $false)
      $request.Option(6) = $false
      $request.SetAutoLogonPolicy(2)
      $request.SetRequestHeader('Authorization', 'Bearer ' + $JoinToken)
      if ($uri.Scheme -eq 'https') { $request.Option(9) = 2048; $request.Option(4) = 13056 }
      $request.SetTimeouts(20000, 20000, 300000, 300000)
      try { $request.Send() } catch { throw 'Cannot download from the platform. Agent was not started. Check the address, network or proxy, then retry.' }
      if ($request.Status -ne 200) {
        $code = ''
        try { $code = $request.GetResponseHeader('X-UIR-Error-Code') } catch { }
        throw (Get-DownloadFailure ([string]$request.Status) $code)
      }
      $bytes = [byte[]]$request.ResponseBody
      if ($request.GetAllResponseHeaders() -match '(?im)^Content-Length:[ \t]*(\d+)[ \t]*\r?$' -and $bytes.Length -ne [long]$Matches[1]) { throw 'Incomplete Agent download' }
      [IO.File]::WriteAllBytes($temp, $bytes)
    } finally { [void][Runtime.InteropServices.Marshal]::FinalReleaseComObject($request) }
  }
  if (([IO.FileInfo]$temp).Length -eq 0) { throw 'Empty Agent download' }
  if ($expected) {
    $stream = [IO.File]::OpenRead($temp)
    $hash = [Security.Cryptography.SHA256]::Create()
    try { $actual = [BitConverter]::ToString($hash.ComputeHash($stream)).Replace('-', '') }
    finally { $stream.Dispose(); $hash.Dispose() }
    if ($actual -ne $expected) { throw 'Agent checksum mismatch. Generate a new connection command.' }
  }
  $binary = Join-Path $parent 'uir-agent.exe'
  Move-Item -LiteralPath $temp -Destination $binary -Force
  $arguments = @('--server', $Server, '--join-token', '-')
  if ($Foreground) { $arguments += '--foreground' }
  if ($Proxy) { $arguments += @('--proxy', $Proxy) }
  if ($DataDir) { $arguments += @('--data-dir', $DataDir) }
  $JoinToken | & $binary @arguments
  if ($LASTEXITCODE -ne 0) { throw "Agent exited with code $LASTEXITCODE" }
} finally {
  if ([IO.File]::Exists($temp)) { [IO.File]::Delete($temp) }
  if ([IO.File]::Exists($headers)) { [IO.File]::Delete($headers) }
}
