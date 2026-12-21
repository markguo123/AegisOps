param([switch]$Launch)
$ErrorActionPreference='Stop'
$repo=Split-Path -Parent $PSScriptRoot
$source=$env:AEGISOPS_LOCAL_TEST_HOME
if (!$source) { $source=Join-Path (Split-Path -Parent $repo) 'AegisOps\local-test' }
$state=Join-Path $PSScriptRoot '.local'
$keys=@('AEGISOPS_PLATFORM_STORE_DSN','AEGISOPS_ENC_KEY','AEGISOPS_LLM_API_KEY','AEGISOPS_ADMIN_PASSWORD','AOPS_CHECK_SCHEMA','AOPS_CHECK_DB','AEGISOPS_PLATFORM_STORE_DRIVER','AEGISOPS_PLATFORM_SERVER_ADDR')
$saved=@{}
foreach ($key in $keys) {$saved[$key]=[Environment]::GetEnvironmentVariable($key)}
Push-Location $repo
try {
    $branch=git branch --show-current
    if ($LASTEXITCODE -or !$branch) { throw 'Select a development branch first.' }
    $version=Select-String -Path internal/store/migrate.go -Pattern '^const schemaVersion = (\d+)\s*$'
    if (!$version) {throw 'Unknown schema version.'}
    $env:AOPS_CHECK_SCHEMA=$version.Matches[0].Groups[1].Value
    if ($branch -notmatch '^[a-zA-Z0-9.-]+$') {throw 'Use a release branch with letters, numbers, dots and hyphens.'}
    $env:AOPS_CHECK_DB='aegisops_test_'+($branch.ToLowerInvariant() -replace '-','_' -replace '\.','_dot_')
    if ($env:AOPS_CHECK_DB.Length -gt 64) {throw 'Branch name too long for test DB.'}
    Write-Host "Checkout: $repo [$branch] DB: $env:AOPS_CHECK_DB schema: $env:AOPS_CHECK_SCHEMA"
    $env:AEGISOPS_PLATFORM_STORE_DSN=$null
    $env:AEGISOPS_ENC_KEY=$null
    $env:AEGISOPS_PLATFORM_STORE_DRIVER='mysql'
    $env:AEGISOPS_PLATFORM_SERVER_ADDR='127.0.0.1:8080'
    foreach ($line in Get-Content -LiteralPath (Join-Path $source 'env.ps1') -Encoding utf8) {
        if ($line -match '^\s*\$env:(AEGISOPS_PLATFORM_STORE_DSN|AEGISOPS_ENC_KEY|AEGISOPS_LLM_API_KEY|AEGISOPS_ADMIN_PASSWORD)\s*=\s*(["''])(.*?)\2\s*(?:#.*)?$') {
            $name=$Matches[1]; $value=$Matches[3]
            if ($Matches[2] -eq '"' -and $value -match '[$\x60]') {throw 'Only literal assignments supported.'}
            [Environment]::SetEnvironmentVariable($name,$value,'Process')
        }
    }
    if (!$env:AEGISOPS_ENC_KEY -or $env:AEGISOPS_PLATFORM_STORE_DSN -notmatch '^(.+@tcp\([^)]+\)/)([^?]+)(\?.*)?$') {throw 'Missing key or unsupported MySQL DSN.'}
    if ($Matches[2] -eq $env:AOPS_CHECK_DB) {throw 'Shared source DB cannot be the target.'}
    $env:AEGISOPS_PLATFORM_STORE_DSN=$Matches[1]+$env:AOPS_CHECK_DB+$Matches[3]
    & go run ./local-test/probe.go
    if ($LASTEXITCODE) {throw 'MySQL check failed.'}
    if (!$Launch) {return}
    New-Item -ItemType Directory -Force $state | Out-Null
    $record=Join-Path $state 'server.json'
    if (Test-Path $record) {throw 'Run stop.ps1 first.'}
    $exe=Join-Path $state 'aopsctl.exe'
    & go build -o $exe ./cmd/aopsctl
    if ($LASTEXITCODE) {throw 'Build failed.'}
    $p=Start-Process -FilePath $exe -ArgumentList 'server --config local-test/config.template.yaml' -WorkingDirectory $repo -WindowStyle Hidden -PassThru
    try {
        @{id=$p.Id; ticks=$p.StartTime.ToUniversalTime().Ticks} | ConvertTo-Json | Set-Content $record
        for ($i=0;$i -lt 60;$i++) {
            if ($p.HasExited) {throw 'Server exited. Check port and local configuration.'}
            $listener=Get-NetTCPConnection -LocalPort 8080 -State Listen -OwningProcess $p.Id -ErrorAction SilentlyContinue
            if ($listener) {
                try {
                    $r=Invoke-WebRequest http://127.0.0.1:8080/readyz -UseBasicParsing -TimeoutSec 2
                    if ($r.StatusCode -eq 200) {Write-Host 'Ready: http://127.0.0.1:8080'; return}
                } catch {}
            }
            Start-Sleep -Seconds 1
        }
        throw 'Server readiness timeout.'
    } catch {
        if (!$p.HasExited) {$p.Kill()}
        Remove-Item -LiteralPath $record -ErrorAction SilentlyContinue
        throw
    }
} finally {
    foreach ($key in $keys) {[Environment]::SetEnvironmentVariable($key,$saved[$key],'Process')}
    Pop-Location
}
