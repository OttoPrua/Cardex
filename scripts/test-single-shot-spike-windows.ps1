[CmdletBinding()]
param(
    [Parameter(Mandatory=$true)][string] $CardeX,
    [Parameter(Mandatory=$true)][string] $TestBinary,
    [Parameter(Mandatory=$true)][string] $FakeCursor,
    [Parameter(Mandatory=$true)][string] $GitExe,
    [Parameter(Mandatory=$true)][string] $GitSh,
    [ValidateSet('All', 'CLIAndFailedRunnerCannotPromote', 'RealDeadlineAndCancellation', 'LostSupervisor', 'RouteAndStartupFailure', 'LegacyControl', 'ConcurrentScheduler', 'DirectDuplicateHostIsDenied')]
    [string] $Case = 'All'
)
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
function Resolve-Exe([string] $Path) {
    $item = Get-Item -LiteralPath $Path
    if ($item.PSIsContainer -or $item.Extension -ine '.exe') { throw "Not an executable file: $Path" }
    return $item.FullName
}
$CardeX = Resolve-Exe $CardeX
$TestBinary = Resolve-Exe $TestBinary
$FakeCursor = Resolve-Exe $FakeCursor
$GitExe = Resolve-Exe $GitExe
$GitSh = Resolve-Exe $GitSh
if ([IO.Path]::GetFileName($GitExe) -ine 'git.exe' -or [IO.Path]::GetFileName($GitSh) -ine 'sh.exe') {
    throw 'Supply explicit Git for Windows git.exe and sh.exe paths.'
}
$family = 'TestSingleShotSpikeWindowsFixture'
$selected = @('CLIAndFailedRunnerCannotPromote', 'RealDeadlineAndCancellation', 'LostSupervisor',
    'RouteAndStartupFailure', 'LegacyControl', 'ConcurrentScheduler', 'DirectDuplicateHostIsDenied')
if ($Case -ne 'All') { $selected = @($Case) }
$expected = @($selected | ForEach-Object { $family + $_ })
$testRun = '^(' + (($expected | ForEach-Object { [regex]::Escape($_) }) -join '|') + ')$'
$system32 = Join-Path $env:SystemRoot 'System32'
$run = Join-Path ([IO.Path]::GetTempPath()) ('cardex-spike-fixture-' + [Guid]::NewGuid().ToString('n'))
[void] (New-Item -ItemType Directory -Path $run)
foreach ($dir in @('home','config','local','temp','data')) {
    [void] (New-Item -ItemType Directory -Path (Join-Path $run $dir))
}
function Invoke-Scrubbed([string] $Exe, [string] $CmdLine) {
    $p = New-Object System.Diagnostics.ProcessStartInfo
    $p.UseShellExecute = $false
    $p.RedirectStandardOutput = $true
    $p.FileName = $Exe
    $p.Arguments = $CmdLine
    $p.WorkingDirectory = $run
    $p.EnvironmentVariables.Clear()
    $envVars = @{
        'SystemRoot'=$env:SystemRoot; 'WINDIR'=$env:SystemRoot;
        'ComSpec'=(Join-Path $system32 'cmd.exe'); 'PATHEXT'='.COM;.EXE;.BAT;.CMD';
        'PATH'=((Split-Path -Parent $GitExe), $system32 -join ';');
        'HOME'=(Join-Path $run 'home'); 'USERPROFILE'=(Join-Path $run 'home');
        'APPDATA'=(Join-Path $run 'config'); 'LOCALAPPDATA'=(Join-Path $run 'local');
        'TEMP'=(Join-Path $run 'temp'); 'TMP'=(Join-Path $run 'temp');
        'TZ'='UTC'; 'CARDEX_HOME'=(Join-Path $run 'data');
        'CARDEX_SH'=$GitSh; 'GIT_CONFIG_NOSYSTEM'='1'; 'GIT_TERMINAL_PROMPT'='0';
        'GIT_AUTHOR_NAME'='CardeX-Fixture'; 'GIT_AUTHOR_EMAIL'='fixture@cardex.invalid';
        'GIT_COMMITTER_NAME'='CardeX-Fixture'; 'GIT_COMMITTER_EMAIL'='fixture@cardex.invalid';
        'CARDEX_SPIKE_TEST_BINARY'=$CardeX; 'CARDEX_SPIKE_WINDOWS_FAKE'=$FakeCursor
    }
    foreach ($kv in $envVars.GetEnumerator()) { $p.EnvironmentVariables[$kv.Key] = [string]$kv.Value }
    $child = [Diagnostics.Process]::Start($p)
    try {
        $captured = $child.StandardOutput.ReadToEnd()
        $child.WaitForExit()
        [Console]::Write($captured)
        if ($child.ExitCode -ne 0) { throw "Fixture command exited $($child.ExitCode): $Exe" }
        return $captured
    } finally {
        $child.Dispose()
    }
}
try {
    Write-Output 'Windows synthetic fixture: no real provider binary, no inherited account environment.'
    Write-Output 'This launcher does NOT enforce outbound blocking. For an offline release gate, run in a separate network-disabled OS sandbox.'
    foreach ($exe in @($CardeX,$TestBinary,$FakeCursor)) {
        Write-Output ((Get-FileHash -Algorithm SHA256 -LiteralPath $exe).Hash.ToLowerInvariant() + '  ' + [IO.Path]::GetFileName($exe))
    }
    $null = Invoke-Scrubbed $CardeX 'version'
    $verdict = Invoke-Scrubbed $TestBinary ('-test.v -test.count=1 -test.timeout=180s -test.run "' + $testRun + '"')
    foreach ($name in $expected) {
        if ($verdict -notmatch ('(?m)^--- PASS: ' + [regex]::Escape($name) + ' \(')) { throw "Missing PASS from the named fixture: $name" }
    }
} finally {
    Remove-Item -LiteralPath $run -Recurse -Force
}
