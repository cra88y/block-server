# Runs this checkout as an isolated local stack: db and nakama only, so nothing reaches Discord or R2.
# Leave it running across client runs; rerun only when server code or config changes.
# Client side: Godot Project Settings > Editor > Run > Main Run Args = --env=local (add --altacc for a second player).
$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

$dirty = if (git status --porcelain) { '-dirty' } else { '' }
$env:SOURCE_COMMIT = "$(git rev-parse --short HEAD)$dirty"
$compose = @('compose', '-p', 'block-local', '-f', 'docker-compose.yml', '-f', 'docker-compose.local.yml', '--env-file', '.env.local')

docker @compose up -d --build --wait block-db nakama
if ($LASTEXITCODE -ne 0) {
    docker @compose logs --tail 50 nakama
    exit $LASTEXITCODE
}

$httpKey = (Get-Content .env.local | Where-Object { $_ -match '^RUNTIME_HTTP_KEY=' }) -replace '^RUNTIME_HTTP_KEY=', ''
$meta = Invoke-RestMethod -Method Post -ContentType 'application/json' -Body '{"client_version":"0.0.0"}' `
    -Uri "http://127.0.0.1:7350/v2/rpc/get_server_meta?http_key=$httpKey&unwrap"
if ($meta -is [string]) { $meta = $meta | ConvertFrom-Json }
Write-Host "local server up · $($meta.build) · cfg $($meta.config_version)" -ForegroundColor Green
Write-Host "stop: docker $($compose -join ' ') down   (add -v to wipe the local database)"
