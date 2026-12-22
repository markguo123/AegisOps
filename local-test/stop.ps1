$ErrorActionPreference='Stop'
$record=Join-Path $PSScriptRoot '.local\server.json'
if (!(Test-Path $record)) {Write-Host 'No local server recorded.'; return}
$server=Get-Content $record -Raw | ConvertFrom-Json
$p=Get-Process -Id $server.id -ErrorAction SilentlyContinue
if ($p) {
    $exe=Join-Path $PSScriptRoot '.local\aopsctl.exe'
    if ($p.Path -ne $exe -or $p.StartTime.ToUniversalTime().Ticks -ne [long]$server.ticks) {throw 'Process identity mismatch. Refusing to stop.'}
    $p.Kill()
    if (!$p.WaitForExit(5000)) {throw 'Stop timed out.'}
}
Remove-Item -LiteralPath $record
Write-Host 'Local server stopped.'
