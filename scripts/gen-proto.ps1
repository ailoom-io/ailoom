$ErrorActionPreference = "Stop"

$Root = Split-Path -Parent $PSScriptRoot
Push-Location $Root
try {
  if (Get-Command buf -ErrorAction SilentlyContinue) {
    buf generate
    Write-Host "Protobuf stubs generated via buf in gen/go"
    return
  }

  $OutDir = Join-Path $Root "gen\go"
  New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
  protoc `
    -I (Join-Path $Root "proto") `
    --go_out=$OutDir `
    --go_opt=paths=source_relative `
    --go-grpc_out=$OutDir `
    --go-grpc_opt=paths=source_relative `
    ailoom/v1/tunnel.proto
  Write-Host "Protobuf stubs generated via protoc in $OutDir"
} finally {
  Pop-Location
}
