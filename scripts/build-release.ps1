param(
    [ValidateSet("linux-amd64", "linux-arm64", "windows-amd64", "all")]
    [string]$Target = "linux-amd64"
)

$ErrorActionPreference = "Stop"

$RepoRoot = Split-Path -Parent $PSScriptRoot
Set-Location $RepoRoot

# Extract current Version from internal/hub/server.go
$serverGo = Get-Content -Raw (Join-Path $RepoRoot "internal\hub\server.go")
$version = "dev"
if ($serverGo -match 'const Version = "([^"]+)"') {
    $version = $Matches[1]
}

function Build-Target {
    param(
        [string]$GOOS,
        [string]$GOARCH
    )
    $label = "$GOOS-$GOARCH"
    $ext = if ($GOOS -eq "windows") { ".exe" } else { "" }
    $outDir = Join-Path $RepoRoot "dist\$label"

    if (Test-Path $outDir) {
        Remove-Item -Recurse -Force $outDir
    }
    New-Item -ItemType Directory -Force -Path (Join-Path $outDir "configs") | Out-Null
    New-Item -ItemType Directory -Force -Path (Join-Path $outDir "deploy\systemd") | Out-Null

    Write-Host "==> Building AILoom v$version for $label (CGO_ENABLED=0)..."
    $env:CGO_ENABLED = "0"
    $env:GOOS = $GOOS
    $env:GOARCH = $GOARCH

    go build -ldflags="-s -w" -o (Join-Path $outDir "ailoom-hub$ext") .\cmd\ailoom-hub
    if ($LASTEXITCODE -ne 0) { throw "build ailoom-hub failed for $label" }

    go build -ldflags="-s -w" -o (Join-Path $outDir "ailoom-agent$ext") .\cmd\ailoom-agent
    if ($LASTEXITCODE -ne 0) { throw "build ailoom-agent failed for $label" }

    Copy-Item "configs\hub.example.json" (Join-Path $outDir "configs\hub.example.json")
    Copy-Item "configs\agent.example.json" (Join-Path $outDir "configs\agent.example.json")
    Copy-Item "deploy\systemd\ailoom-hub.service" (Join-Path $outDir "deploy\systemd\ailoom-hub.service")
    Copy-Item "deploy\systemd\ailoom-agent.service" (Join-Path $outDir "deploy\systemd\ailoom-agent.service")
    Copy-Item "LICENSE" (Join-Path $outDir "LICENSE")
    Copy-Item "README.md" (Join-Path $outDir "README.md")

    $archiveBase = "ailoom-v$version-$label"
    if ($GOOS -eq "windows") {
        $zipPath = Join-Path $RepoRoot "dist\$archiveBase.zip"
        if (Test-Path $zipPath) { Remove-Item -Force $zipPath }
        Compress-Archive -Path "$outDir\*" -DestinationPath $zipPath
        Write-Host "    Packaged: $zipPath"
    } else {
        $tarPath = Join-Path $RepoRoot "dist\$archiveBase.tar.gz"
        if (Test-Path $tarPath) { Remove-Item -Force $tarPath }
        tar -czf $tarPath -C (Join-Path $RepoRoot "dist") $label
        if ($LASTEXITCODE -ne 0) { throw "tar failed for $label" }
        Write-Host "    Packaged: $tarPath"
    }
}

$origGOOS = $env:GOOS
$origGOARCH = $env:GOARCH
$origCGO = $env:CGO_ENABLED

try {
    switch ($Target) {
        "linux-amd64"   { Build-Target -GOOS "linux"   -GOARCH "amd64" }
        "linux-arm64"   { Build-Target -GOOS "linux"   -GOARCH "arm64" }
        "windows-amd64" { Build-Target -GOOS "windows" -GOARCH "amd64" }
        "all" {
            Build-Target -GOOS "linux"   -GOARCH "amd64"
            Build-Target -GOOS "linux"   -GOARCH "arm64"
            Build-Target -GOOS "windows" -GOARCH "amd64"
        }
    }
} finally {
    $env:GOOS = $origGOOS
    $env:GOARCH = $origGOARCH
    $env:CGO_ENABLED = $origCGO
}

Write-Host "Done! Artifacts are in $RepoRoot\dist"
