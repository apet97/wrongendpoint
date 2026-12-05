#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

VERSION="${1:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
LDFLAGS="-s -w -X github.com/apet97/wrongendpoint/internal/config.Version=$VERSION"

if [ ! -f internal/web/dist/index.html ]; then
  echo "internal/web/dist/index.html is missing. Run 'make web' first." >&2
  exit 1
fi

[ "${KEEP_DIST:-}" = 1 ] || rm -rf dist
mkdir -p dist
for target in ${TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64}; do
  os="${target%/*}"
  arch="${target#*/}"
  ext=""
  [ "$os" = windows ] && ext=".exe"
  name="wrongendpoint_${VERSION}_${os}_${arch}"
  out="dist/$name"
  mkdir -p "$out"
  echo "building $name"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "$LDFLAGS" -o "$out/wrongendpoint$ext" ./cmd/wrongendpoint
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "$LDFLAGS" -o "$out/wrongendpoint-server$ext" ./cmd/wrongendpoint-server
  cp LICENSE NOTICE THIRD_PARTY_NOTICES.txt README.md "$out/"
  if [ "$os" = windows ]; then
    (cd dist && zip -qr "$name.zip" "$name")
  else
    tar -C dist -czf "dist/$name.tar.gz" "$name"
  fi
  rm -rf "$out"
done
(cd dist && shasum -a 256 wrongendpoint_* > SHA256SUMS)
echo "wrote:"
ls -1 dist
