# Run from any directory with the pinned tools on PATH.
$ErrorActionPreference = 'Stop'
$versions = [ordered]@{
    'protoc' = 'libprotoc 36.2'
    'protoc-gen-go' = 'protoc-gen-go v1.36.12'
    'protoc-gen-go-grpc' = 'protoc-gen-go-grpc 1.6.2'
}
foreach ($tool in $versions.Keys) {
    $version = & $tool --version
    if ($LASTEXITCODE -ne 0 -or ($version -replace '\.exe ', ' ') -ne $versions[$tool]) {
        throw "Expected $($versions[$tool]), found $version"
    }
}
Push-Location $PSScriptRoot
try {
    protoc -I . --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative nucleus/v1/database.proto
    if ($LASTEXITCODE -ne 0) { throw 'Protobuf generation failed' }
} finally {
    Pop-Location
}
