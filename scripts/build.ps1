# Build mcp-ssh for multiple platforms on Windows.
#
#   .\scripts\build.ps1              # all targets
#   .\scripts\build.ps1 -Filter linux
#   $env:VERSION="1.2.3"; .\scripts\build.ps1
#
# Output goes to dist\. All builds are static (CGO disabled).
[CmdletBinding()]
param(
    [string]$Filter = ""
)

$ErrorActionPreference = "Stop"
Set-Location (Split-Path -Parent $PSScriptRoot)

$bin = "mcp-ssh"
$version = $env:VERSION
if (-not $version) {
    try { $version = (git describe --tags --always --dirty 2>$null) } catch { $version = "dev" }
    if (-not $version) { $version = "dev" }
}
$ldflags = "-s -w"
$dist = "dist"

$matrix = @(
    "windows/amd64",
    "windows/arm64",
    "linux/amd64",
    "linux/arm64",
    "darwin/amd64",
    "darwin/arm64"
)
if ($Filter) {
    $matrix = $matrix | Where-Object { $_ -like "*$Filter*" }
}

if (Test-Path $dist) { Remove-Item -Recurse -Force $dist }
New-Item -ItemType Directory -Path $dist | Out-Null

Write-Host "building $bin $version"
foreach ($pair in $matrix) {
    $os, $arch = $pair.Split("/")
    $ext = if ($os -eq "windows") { ".exe" } else { "" }
    $out = Join-Path $dist "${bin}_${version}_${os}_${arch}${ext}"

    Write-Host "  -> $out"
    $env:CGO_ENABLED = "0"
    $env:GOOS = $os
    $env:GOARCH = $arch
    go build -trimpath -ldflags $ldflags -o $out .
    if ($LASTEXITCODE -ne 0) { throw "build failed for $pair" }
}
Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue

# Checksums for release artifacts.
Push-Location $dist
Get-ChildItem -File | Where-Object { $_.Name -ne "SHA256SUMS" } | ForEach-Object {
    $hash = (Get-FileHash -Algorithm SHA256 $_.FullName).Hash.ToLower()
    "$hash  $($_.Name)"
} | Set-Content -Encoding ASCII SHA256SUMS
Pop-Location

Write-Host "done. artifacts in $dist\"
Get-ChildItem $dist | Select-Object -ExpandProperty Name
