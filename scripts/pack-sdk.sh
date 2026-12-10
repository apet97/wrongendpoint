#!/bin/sh
# Pack @wrongendpoint/sdk for a release: scripts/pack-sdk.sh VERSION OUTDIR
# Builds sdk/typescript, stamps VERSION (without the leading v) into a staged copy and
# writes OUTDIR/wrongendpoint-sdk-X.Y.Z.tgz with npm pack (fixed entry times and order).
set -eu
cd "$(dirname "$0")/.."
VERSION=${1:?usage: scripts/pack-sdk.sh VERSION OUTDIR}
OUT=$(cd "${2:?usage: scripts/pack-sdk.sh VERSION OUTDIR}" && pwd -P)
STAGE=$(mktemp -d "${TMPDIR:-/tmp}/we-sdk.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT INT TERM
pnpm --filter @wrongendpoint/sdk build >"$STAGE/build.log" 2>&1 || { cat "$STAGE/build.log" >&2; exit 1; }
python3 -I scripts/release_tool.py sdk-stage --sdk sdk/typescript --root . --version "$VERSION" --out "$STAGE/package"
(cd "$STAGE/package" && npm pack --ignore-scripts --silent --pack-destination "$OUT" >/dev/null)
file="$OUT/wrongendpoint-sdk-${VERSION#v}.tgz"
[ -f "$file" ] || { echo "pack-sdk: npm pack did not write $file" >&2; exit 1; }
echo "$file"
