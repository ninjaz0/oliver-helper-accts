# The drill on Windows without a person: an update while the program runs, and a
# release that does not start. Uses only the trial build and its data. Needs the
# output of drill.sh build with WINDOWS=1 or WINDOWS=only.
#
#   powershell -File cmd\accts-drill\windows-check.ps1 -Dir <folder>
param([Parameter(Mandatory)][string]$Dir)
$ErrorActionPreference = 'Stop'
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$data = Join-Path $env:APPDATA 'oliver-accts-trial'
$home1 = Join-Path $env:LOCALAPPDATA 'accts drill 演练'
$app = Join-Path $home1 'OliverACCTS.exe'
$log = Join-Path $data 'logs\desktop.log'
$failed = $false
function Running { Get-Process OliverACCTS -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $app } }
function Hash($p) { (Get-FileHash -Algorithm SHA256 $p).Hash }
function Logged($text) { (Test-Path $log) -and (Select-String -Path $log -SimpleMatch $text -Quiet) }
function Wait-For($what, $seconds, [scriptblock]$ok) {
  $began = Get-Date
  while (((Get-Date) - $began).TotalSeconds -lt $seconds) {
    if (& $ok) { Write-Host ("ok   {0} ({1:n1}s)" -f $what, ((Get-Date) - $began).TotalSeconds); return }
    Start-Sleep -Milliseconds 300
  }
  Write-Host "FAIL $what"; $script:failed = $true
}
Running | Stop-Process -Force
foreach ($d in $data, $home1) { if (Test-Path $d) { Remove-Item -Recurse -Force $d } }
New-Item -ItemType Directory -Force $home1 | Out-Null
$one, $two, $nine = 1, 2, 9 | ForEach-Object { Join-Path $Dir "build-$_\$arch\OliverACCTS.exe" }
Copy-Item $one $app
go build -o "$Dir\accts-drill.exe" ./cmd/accts-drill
if ($LASTEXITCODE -ne 0) { exit 1 }
& "$Dir\accts-drill.exe" push -dir $Dir -build 0
$server = Start-Process -PassThru -WindowStyle Hidden "$Dir\accts-drill.exe" -ArgumentList 'serve', '-dir', "`"$Dir`"" -RedirectStandardError "$Dir\server.log"
try {
  Write-Host '== 1. the program runs'
  Start-Process $app
  Wait-For 'program runs' 60 { [bool](Running) -and (Test-Path $log) }
  Start-Sleep 5
  Write-Host '== 2. push 9002'
  & "$Dir\accts-drill.exe" push -dir $Dir -build 9002
  Wait-For '9002 installed' 120 { (Test-Path $app) -and (Hash $app) -eq (Hash $two) }
  Wait-For '9002 accepted' 90 { Logged '0.0.2 works' }
  Wait-For 'program runs' 30 { [bool](Running) }
  $mark = Get-Item $app -Stream Zone.Identifier -ErrorAction SilentlyContinue
  Write-Host "marked as downloaded: $([bool]$mark)"
  Write-Host '   clicking on it while it runs'
  1..5 | ForEach-Object { Start-Process $app; Start-Sleep 1 }
  Wait-For 'the old program is deleted' 120 { (Logged '0.0.2 has settled') -and -not (Get-ChildItem -Force $home1 -Filter '*.update-*') }
  Wait-For 'still 9002' 5 { (Hash $app) -eq (Hash $two) }
  Write-Host '== 3. push 9009, which ends right after the start'
  & "$Dir\accts-drill.exe" push -dir $Dir -build 9009
  Wait-For 'went back' 150 { Logged 'going back to 0.0.2' }
  Wait-For '9002 installed again' 60 { (Test-Path $app) -and (Hash $app) -eq (Hash $two) }
  Wait-For 'program runs' 60 { [bool](Running) }
  Start-Sleep 25
  $tries = @(Select-String -Path $log -SimpleMatch 'installing 0.0.9').Count
  Write-Host "attempts for 9009: $tries (wanted 1)"
  if ($tries -ne 1) { $failed = $true }
  Get-Content (Join-Path $data 'update-notes.json')
} finally {
  Write-Host '== log'
  if (Test-Path $log) { Select-String -Path $log -Pattern 'update|panic|ERROR' | Select-Object -Last 60 | ForEach-Object { $_.Line } }
  Write-Host '== folder'
  Get-ChildItem -Force $home1 | Format-Table Name, Length
  Write-Host '== Defender'
  Get-MpThreatDetection -ErrorAction SilentlyContinue | Select-Object -Last 5 | Format-List ProcessName, Resources, ThreatID
  Running | Stop-Process -Force
  Stop-Process -Id $server.Id -Force -ErrorAction SilentlyContinue
  Start-Sleep 1
  foreach ($d in $data, $home1) { if (Test-Path $d) { Remove-Item -Recurse -Force $d -ErrorAction SilentlyContinue } }
}
if ($failed) { Write-Host 'DRILL FAILED'; exit 1 }
Write-Host 'DRILL PASSED'
