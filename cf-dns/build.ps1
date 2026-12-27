param(
    [string]$GOARCH = "arm64"
)

$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot

$env:CGO_ENABLED = "0"
$env:GOOS = "linux"
$env:GOARCH = $GOARCH

go build -trimpath -ldflags="-s -w" -o ddns .
Write-Output "built linux/$GOARCH binary: $(Join-Path $PSScriptRoot 'ddns')"
