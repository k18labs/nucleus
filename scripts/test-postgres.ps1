[CmdletBinding()]
param(
    [ValidateSet('Start', 'Stop')]
    [string]$Action = 'Start',

    [ValidateRange(1, 300)]
    [int]$WaitTimeoutSeconds = 60
)

$ErrorActionPreference = 'Stop'
$composeFile = Join-Path $PSScriptRoot '../build/postgres-test.compose.yaml'
$compose = @('compose', '--project-name', 'nucleus-postgres-test', '--file', $composeFile)

if ($Action -eq 'Stop') {
    docker @compose down --volumes postgres
    if ($LASTEXITCODE -ne 0) {
        throw 'Could not remove the nucleus-postgres-test Compose service and volume.'
    }
    return
}

docker @compose up --detach --wait --wait-timeout $WaitTimeoutSeconds postgres
if ($LASTEXITCODE -ne 0) {
    throw 'The nucleus-postgres-test Compose service failed to start or become ready.'
}

Write-Output 'postgres://nucleus_test:nucleus_test@127.0.0.1:55432/nucleus_test?sslmode=disable'
