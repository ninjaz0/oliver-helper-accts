# The drill on Windows without a person: an update while the program runs, a
# release that does not start, interruptions, a release held back meanwhile, a
# Core that fails, a window that keeps crashing and installers that get in the
# way of each other. Uses only the trial build and its data. Needs the
# output of drill.sh build with WINDOWS=1 or WINDOWS=only.
#
#   powershell -File cmd\accts-drill\windows-check.ps1 -Dir <folder>
#
# -Person is for the package that drill.sh makes for a real computer: somebody
# closes the window for signing in, and all that happens is kept in a file.
param([Parameter(Mandatory)][string]$Dir, [switch]$Person)
$ErrorActionPreference = 'Stop'
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$data = Join-Path $env:APPDATA 'oliver-accts-trial'
$home1 = Join-Path $env:LOCALAPPDATA 'accts drill 演练'
$app = Join-Path $home1 'OliverACCTS.exe'
$log = Join-Path $data 'logs\desktop.log'
$failed = $false
function Running { Get-Process OliverACCTS -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $app } }
# Nothing while the file is being exchanged: whoever waits looks again.
function Hash($p) { try { (Get-FileHash -Algorithm SHA256 $p -ErrorAction Stop).Hash } catch [System.IO.IOException] { '' } catch { if ("$_" -match 'used by another process') { '' } else { throw } } }
function Logged($text) { (Test-Path $log) -and (Select-String -Path $log -SimpleMatch $text -Quiet) }
function Check($what, [bool]$ok) { if ($ok) { Write-Host "ok   $what" } else { Write-Host "FAIL $what"; $script:failed = $true } }
function Push-Build($build) { & "$Dir\accts-drill.exe" push -dir $Dir -build $build }
# ToFirst: the first version again, as if nothing had happened.
function ToFirst($arguments) {
  Push-Build 0
  Remove-Item -Force -ErrorAction SilentlyContinue "$Dir\slow"
  Running | Stop-Process -Force
  Wait-For 'the program ended' 30 { -not (Running) }
  if ($failed -and (Test-Path $log)) { Get-Content $log -Tail 40 }
  foreach ($d in $data, $home1) { if (Test-Path $d) { Remove-Item -Recurse -Force $d } }
  New-Item -ItemType Directory -Force $home1, $data | Out-Null
  Copy-Item $one $app
  if ($arguments) { Start-Process $app -ArgumentList $arguments } else { Start-Process $app }
  Wait-For 'program runs' 60 { [bool](Running) -and (Test-Path $log) }
  Start-Sleep 5
}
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
if (-not (Test-Path "$Dir\accts-drill.exe")) {
  go build -o "$Dir\accts-drill.exe" ./cmd/accts-drill
  if ($LASTEXITCODE -ne 0) { exit 1 }
}
if ($Person) { Start-Transcript -Path (Join-Path $Dir '结果.txt') -Force | Out-Null }
# The window for signing in is another process of the same program.
function Signin-Window { Get-CimInstance Win32_Process -Filter "Name='OliverACCTS.exe'" | Where-Object { $_.CommandLine -like '*--signin-window*' } }
& "$Dir\accts-drill.exe" push -dir $Dir -build 0
$server = Start-Process -PassThru -WindowStyle Hidden "$Dir\accts-drill.exe" -ArgumentList 'serve', '-dir', "`"$Dir`"" -RedirectStandardError "$Dir\server.log"
try {
  Write-Host '== 1. the program runs'
  Start-Process $app -ArgumentList '--drill-signin'
  Wait-For 'program runs' 60 { [bool](Running) -and (Test-Path $log) }
  Wait-For 'the window for signing in is open' 60 { [bool](Signin-Window) }
  Start-Sleep 5
  Write-Host '== 2. push 9002 while the window is open'
  & "$Dir\accts-drill.exe" push -dir $Dir -build 9002
  Start-Sleep 45
  if ([bool](Signin-Window) -and (Hash $app) -eq (Hash $one) -and -not (Logged 'installing 0.0.2')) { Write-Host 'ok   the update waits for the window' }
  else { Write-Host 'FAIL the update did not wait for the window'; $failed = $true }
  if (-not (Select-String -Path "$Dir\server.log" -SimpleMatch '/api/releases/signed/9002' -Quiet)) { Write-Host 'FAIL the program has not heard about 9002'; $failed = $true }
  if ($Person) { Write-Host '>>> 请现在关闭「登录 ChatGPT 账号」窗口' -ForegroundColor Yellow }
  else { Signin-Window | ForEach-Object { $null = (Get-Process -Id $_.ProcessId).CloseMainWindow() } }
  Wait-For 'the window has closed' $(if ($Person) { 600 } else { 30 }) { -not (Signin-Window) }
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
  if (-not $Person) {
    $cut = Join-Path $data 'drill-cut'
    Write-Host '== 4. the power goes right before the programs are exchanged'
    ToFirst
    Set-Content $cut 'before install'
    Push-Build 9002
    Wait-For 'interrupted' 120 { -not (Test-Path $cut) }
    Start-Sleep 2
    Check 'nothing runs, 9001 is installed' (-not (Running) -and (Hash $app) -eq (Hash $one))
    Start-Process $app
    Wait-For 'seen at the next start' 30 { Logged 'was interrupted before it began' }
    Wait-For '9002 installed after all' 120 { (Hash $app) -eq (Hash $two) }
    Wait-For '9002 accepted' 90 { Logged '0.0.2 works' }
    Write-Host '== 5. and right after that'
    ToFirst
    Set-Content $cut 'after install'
    Push-Build 9002
    Wait-For 'interrupted' 120 { -not (Test-Path $cut) }
    Start-Sleep 2
    Check 'nothing runs, 9002 is installed' (-not (Running) -and (Hash $app) -eq (Hash $two))
    Start-Process $app
    Wait-For 'the old program is deleted' 120 { (Logged '0.0.2 has settled') -and -not (Get-ChildItem -Force $home1 -Filter '*.update-*') }
    Check '9002 runs' ([bool](Running) -and (Hash $app) -eq (Hash $two))
    Write-Host '== 6. the push is held while the update waits for a window'
    ToFirst '--drill-signin'
    Wait-For 'the window for signing in is open' 60 { [bool](Signin-Window) }
    Push-Build 9002
    Start-Sleep 30
    Push-Build 0
    Signin-Window | ForEach-Object { $null = (Get-Process -Id $_.ProcessId).CloseMainWindow() }
    Wait-For 'the window has closed' 30 { -not (Signin-Window) }
    Start-Sleep 45
    Check '9001 stays and runs' ([bool](Running) -and (Hash $app) -eq (Hash $one) -and -not (Logged 'installing 0.0.2'))
    Push-Build 9002
    Wait-For '9002 installed once it is pushed again' 120 { (Hash $app) -eq (Hash $two) }
    Wait-For '9002 accepted' 90 { Logged '0.0.2 works' }
    Write-Host '== 7. the window opens, but the Core of the new version fails'
    ToFirst
    Set-Content (Join-Path $data 'drill-core') '9002'
    Push-Build 9002
    Wait-For 'went back' 150 { Logged 'going back to 0.0.1' }
    Wait-For '9001 installed again' 60 { (Hash $app) -eq (Hash $one) }
    Wait-For 'program runs' 60 { [bool](Running) }
    Write-Host '== 8. accepted, but it crashes again and again'
    ToFirst
    Set-Content (Join-Path $data 'drill-crash') '9002'
    Push-Build 9002
    Wait-For '9002 accepted' 150 { Logged '0.0.2 works' }
    1..3 | ForEach-Object { Wait-For "crash $_" 40 { -not (Running) }; Start-Process $app; Start-Sleep 2 }
    Wait-For 'went back' 60 { Logged 'going back to 0.0.1' }
    Wait-For '9001 installed again' 60 { (Hash $app) -eq (Hash $one) }
    Wait-For 'program runs' 60 { [bool](Running) }
    Start-Sleep 20
    Check '9002 is not tried again' ((Hash $app) -eq (Hash $one))
    Write-Host '== 9. the push is held when the old version has already ended'
    ToFirst
    Set-Content (Join-Path $data 'drill-wait') 'ask'
    Push-Build 9002
    Wait-For 'the installer is about to begin' 120 { Test-Path (Join-Path $data 'drill-waiting') }
    Push-Build 0
    Remove-Item -Force (Join-Path $data 'drill-wait')
    Wait-For 'not installed' 20 { Logged '0.0.2 is not wanted any more' }
    Wait-For 'program runs' 60 { [bool](Running) }
    Start-Sleep 20
    Check '9001 stays' ((Hash $app) -eq (Hash $one))
    Write-Host '== 10. two installers start at the same time'
    ToFirst
    Set-Content (Join-Path $data 'drill-twice') ''
    Push-Build 9002
    Wait-For 'there were two' 120 { -not (Test-Path (Join-Path $data 'drill-twice')) }
    Wait-For '9002 installed' 180 { (Test-Path $app) -and (Hash $app) -eq (Hash $two) }
    Wait-For '9002 accepted' 90 { Logged '0.0.2 works' }
    Check 'it runs, nothing went back' ([bool](Running) -and -not (Logged 'going back'))
    Write-Host '== 11. the installer ends before it takes over'
    ToFirst
    $before = @(Running)[0].Id
    Set-Content $cut 'before save ready'
    Push-Build 9002
    Wait-For 'interrupted' 120 { -not (Test-Path $cut) }
    Wait-For 'the old version notices' 20 { Logged 'attempt for build 9002' }
    Check 'it is still the same program' (@(Running).Id -contains $before)
    Wait-For '9002 installed at the next attempt' 120 { (Test-Path $app) -and (Hash $app) -eq (Hash $two) }
    Wait-For '9002 accepted' 90 { Logged '0.0.2 works' }
    Write-Host '== 12. somebody keeps the record open when the installer gives up'
    ToFirst
    Set-Content (Join-Path $data 'drill-wait') 'ask'
    Push-Build 9002
    Wait-For 'the installer is about to begin' 120 { Test-Path (Join-Path $data 'drill-waiting') }
    Push-Build 0
    $held = [IO.File]::Open((Join-Path $data 'update-handoff.json'), 'Open', 'Read', 'None')
    try {
      Remove-Item -Force (Join-Path $data 'drill-wait')
      Wait-For 'not installed' 20 { Logged '0.0.2 is not wanted any more' }
      Start-Sleep -Milliseconds 1800
    } finally { $held.Close() }
    Wait-For 'program runs' 60 { [bool](Running) }
    Start-Sleep 10
    Check '9001 still runs, the record is gone' ([bool](Running) -and (Hash $app) -eq (Hash $one) -and -not (Test-Path (Join-Path $data 'update-handoff.json')))
    Push-Build 9002
    Wait-For '9002 installed after all' 120 { (Test-Path $app) -and (Hash $app) -eq (Hash $two) }
    Wait-For '9002 accepted' 90 { Logged '0.0.2 works' }
  }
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
Write-Host $(if ($failed) { 'DRILL FAILED' } else { 'DRILL PASSED' })
if ($Person) {
  # What only a real computer can tell.
  Get-CimInstance Win32_OperatingSystem | Format-List Caption, Version, BuildNumber
  Get-CimInstance -Namespace root/SecurityCenter2 -ClassName AntiVirusProduct -ErrorAction SilentlyContinue | Format-Table displayName
  $sac = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\CI\Policy' -ErrorAction SilentlyContinue).VerifiedAndReputablePolicyState
  Write-Host "Smart App Control: $sac (0 off, 1 on, 2 evaluation)"
  Stop-Transcript | Out-Null
}
if ($failed) { exit 1 }
