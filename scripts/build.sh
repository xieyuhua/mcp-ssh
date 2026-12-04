#!/usr/bin/env bash
# Build mcp-ssh for multiple platforms in one shot.
#
#   ./scripts/build.sh            # all targets
#   ./scripts/build.sh linux      # only linux/{amd64,arm64}
#   VERSION=1.2.3 ./scripts/build.sh
#
# Output goes to dist/. All builds are static (CGO disabled).
set -euo pipefail

cd "$(dirname "$0")/.."

BIN="mcp-ssh"
VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
LDFLAGS="-s -w"
DIST="dist"

# os/arch pairs. Windows gets .exe automatically.
MATRIX=(
  "windows/amd64"
  "windows/arm64"
  "linux/amd64"
  "linux/arm64"
  "darwin/amd64"
  "darwin/arm64"
)

filter="${1:-}"
if [[ -n "$filter" ]]; then
  MATRIX=("${MATRIX[@]/*"$filter"*/}")
  # Remove empty entries left by a non-matching filter.
  tmp=()
  for m in "${MATRIX[@]}"; do [[ -n "$m" ]] && tmp+=("$m"); done
  MATRIX=("${tmp[@]}")
fi

rm -rf "$DIST"
mkdir -p "$DIST"

echo "building $BIN $VERSION"
for pair in "${MATRIX[@]}"; do
  os="${pair%/*}"
  arch="${pair#*/}"
  ext=""
  [[ "$os" == "windows" ]] && ext=".exe"
  out="$DIST/${BIN}_${VERSION}_${os}_${arch}${ext}"

  echo "  -> $out"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
    go build -trimpath -ldflags "$LDFLAGS" -o "$out" .
done

# Checksums for release artifacts.
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$DIST" && sha256sum * > SHA256SUMS)
elif command -v shasum >/dev/null 2>&1; then
  (cd "$DIST" && shasum -a 256 * > SHA256SUMS)
fi

echo "done. artifacts in $DIST/"
ls -1 "$DIST"
