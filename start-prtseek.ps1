param([switch]$NoBrowser, [switch]$Build, [int]$Port = 8789, [int]$ProxyPort = 8790)
# Compatibility shim. start-local.cmd is the single source of truth for the port,
# the stale-instance kill and the build-if-missing step; this file exists only so
# that a PowerShell invocation keeps working.
$ErrorActionPreference = 'Stop'
$root = [IO.Path]::GetFullPath($PSScriptRoot)
$launcher = Join-Path $root 'start-local.cmd'
if (!(Test-Path -LiteralPath $launcher)) { throw "launcher missing: $launcher" }
Write-Host "prtseek: delegating to start-local.cmd (port $Port / proxy $ProxyPort)"
& cmd.exe /c "`"$launcher`""
exit $LASTEXITCODE
