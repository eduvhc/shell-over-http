#!/usr/bin/env bash
# Build release binaries for every supported platform into dist/.
#
#   scripts/build-release.sh [version]
#
# version defaults to `git describe` (e.g. v1.0.0 or v1.0.0-3-gabc123).
set -euo pipefail

cd "$(dirname "$0")/.."

VERSION="${1:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
OUT="dist"
PKG="./cmd/server"
LDFLAGS="-s -w -X main.version=${VERSION}"

rm -rf "$OUT"
mkdir -p "$OUT"

# platform list: GOOS/GOARCH (bash-based; Linux and macOS only)
platforms=(
  "linux/amd64"
  "linux/arm64"
  "darwin/amd64"
  "darwin/arm64"
)

echo "building shell-over-http ${VERSION}"
for p in "${platforms[@]}"; do
  os="${p%/*}"; arch="${p#*/}"
  bin="shell-over-http_${VERSION}_${os}_${arch}"
  echo "  -> $bin"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
    go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/$bin" "$PKG"
done

# checksums for verification
( cd "$OUT" && sha256sum shell-over-http_* > SHA256SUMS )

echo
echo "artifacts in $OUT/:"
ls -1 "$OUT"
echo
echo "done. ${VERSION}"
