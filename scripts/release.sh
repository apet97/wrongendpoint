#!/bin/sh
# Reproducible release build: scripts/release.sh VERSION
#
# Writes into ${WE_RELEASE_DIST:-dist}:
#   wrongendpoint_VERSION_OS_ARCH.tar.gz|zip     server, CLI, LICENSE, NOTICE, THIRD_PARTY_NOTICES.md
#   wrongendpoint-sdk-X.Y.Z.tgz                  packed @wrongendpoint/sdk
#   terraform-provider-wrongendpoint_X.Y.Z_OS_ARCH.zip   when integrations/terraform exists
#   wrongendpoint_VERSION_oci.tar                OCI layout: image index for linux/amd64 and linux/arm64
#   release-manifest.json, SHA256SUMS            recorded inputs, matrix and digests
#
# The build starts from an empty web bundle, regenerates the OpenAPI document, agent guide
# and TypeScript types and fails if they drift from the committed copies. Every timestamp
# comes from the commit time (SOURCE_DATE_EPOCH), so two builds of one commit with the same
# toolchain produce identical digests. The images reuse the archived Linux binaries through
# the Dockerfile's runtime stage. WE_RELEASE_BUILDER selects a docker buildx builder.
#
# The toolchain must match scripts/release-toolchain.env exactly. The output directory must
# be ./dist or lie outside the checkout, and may contain only files from an earlier release
# build; only those are removed.
set -eu
cd "$(dirname "$0")/.."
ROOT=$(pwd -P)

VERSION="${1:-${WE_RELEASE_VERSION:-}}"
if ! printf '%s' "$VERSION" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
  echo "usage: scripts/release.sh vMAJOR.MINOR.PATCH[-PRERELEASE]" >&2
  exit 2
fi
PKG_VERSION="${VERSION#v}"
TARGETS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64"
LDFLAGS="-s -w -X github.com/apet97/wrongendpoint/internal/config.Version=$VERSION"
release_tool() { python3 -I "$ROOT/scripts/release_tool.py" "$@"; }

# ---- output directory: ./dist or a directory outside the checkout, holding only release files
refuse_out() {
  echo "release: refusing output directory $1: $2" >&2
  exit 1
}
OUT="${WE_RELEASE_DIST:-dist}"
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd -P)
[ "$OUT" != / ] || refuse_out "$OUT" "it is the file system root"
case "$ROOT/" in "$OUT"/*) refuse_out "$OUT" "it is the checkout or one of its parents" ;; esac
case "$OUT/" in "$ROOT"/*) [ "$OUT" = "$ROOT/dist" ] || refuse_out "$OUT" "only $ROOT/dist may be used inside the checkout" ;; esac
is_release_file() {
  case "$1" in
    release-manifest.json | SHA256SUMS | wrongendpoint_v*.tar.gz | wrongendpoint_v*.zip | wrongendpoint_v*_oci.tar | \
      wrongendpoint-sdk-*.tgz | terraform-provider-wrongendpoint_*.zip) return 0 ;;
  esac
  return 1
}
STALE=""
for entry in "$OUT"/* "$OUT"/.[!.]* "$OUT"/..?*; do
  [ -e "$entry" ] || [ -L "$entry" ] || continue
  name=${entry##*/}
  if [ -L "$entry" ] || [ ! -f "$entry" ] || ! is_release_file "$name"; then
    refuse_out "$OUT" "$name is not a release artifact from an earlier build"
  fi
  STALE="$STALE $name"
done

# ---- pinned toolchain
# shellcheck source=/dev/null
. "$ROOT/scripts/release-toolchain.env"
for tool in git go node pnpm npm python3 docker; do
  command -v "$tool" >/dev/null 2>&1 || { echo "release: $tool is required" >&2; exit 1; }
done
docker buildx version >/dev/null 2>&1 || { echo "release: docker buildx is required for the OCI layout" >&2; exit 1; }
BUILDKIT=$(docker buildx inspect ${WE_RELEASE_BUILDER:+"$WE_RELEASE_BUILDER"} --bootstrap 2>/dev/null | sed -n 's/^BuildKit version: *//p' | head -n 1)
for pin in "go:$(go env GOVERSION):$WE_RELEASE_GO" "node:$(node --version):v$WE_RELEASE_NODE" "npm:$(npm --version):$WE_RELEASE_NPM" \
  "pnpm:$(pnpm --version):$WE_RELEASE_PNPM" "BuildKit:$BUILDKIT:$WE_RELEASE_BUILDKIT"; do
  tool=${pin%%:*} rest=${pin#*:}
  if [ "${rest%%:*}" != "${rest#*:}" ]; then
    echo "release: $tool ${rest%%:*} differs from the pinned ${rest#*:} in scripts/release-toolchain.env" >&2
    exit 1
  fi
done

REVISION=$(git rev-parse HEAD)
DIRTY=false
[ -z "$(git status --porcelain --untracked-files=normal)" ] || DIRTY=true
SOURCE_DATE_EPOCH=$(git log -1 --format=%ct HEAD)
export SOURCE_DATE_EPOCH CGO_ENABLED=0 GOFLAGS=-trimpath
RUNTIME_IMAGE=$(sed -n 's/^ARG RUNTIME_IMAGE=//p' Dockerfile)
case "$RUNTIME_IMAGE" in *@sha256:*) ;; *) echo "release: Dockerfile RUNTIME_IMAGE is not pinned by digest" >&2; exit 1 ;; esac

STAGE=$(mktemp -d "${TMPDIR:-/tmp}/we-release.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT INT TERM
for name in $STALE; do
  rm -f "$OUT/$name"
done
echo "release $VERSION from $REVISION (dirty=$DIRTY, SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH) into $OUT"
echo "build host $(go env GOHOSTOS)/$(go env GOHOSTARCH) (recorded in this log only; the manifest is host-independent)"

# ---- web bundle from an empty dist
find internal/web/dist -mindepth 1 ! -name .gitkeep -exec rm -rf {} +
pnpm --filter @wrongendpoint/web build >"$STAGE/web.log" 2>&1 || { cat "$STAGE/web.log" >&2; exit 1; }
if [ ! -f internal/web/dist/index.html ] || ! ls internal/web/dist/assets/*.js >/dev/null 2>&1; then
  echo "release: the web build did not produce index.html and JavaScript assets" >&2
  exit 1
fi
WEB_DIGEST=$(release_tool tree-hash internal/web/dist)

# ---- generated contracts: regenerate and compare
go run ./cmd/wrongendpoint-server openapi >"$STAGE/openapi.yaml"
go run ./cmd/wrongendpoint-server openapi -llms >"$STAGE/llms.txt"
pnpm --filter @wrongendpoint/sdk exec openapi-typescript "$ROOT/api/openapi.yaml" -o "$STAGE/openapi.ts" \
  --default-non-nullable false >"$STAGE/types.log" 2>&1 || { cat "$STAGE/types.log" >&2; exit 1; }
for pair in "openapi.yaml:api/openapi.yaml" "llms.txt:api/llms.txt" "openapi.ts:sdk/typescript/src/generated/openapi.ts"; do
  if ! cmp -s "$STAGE/${pair%%:*}" "${pair#*:}"; then
    echo "release: ${pair#*:} differs from the regenerated copy; run 'make openapi' and commit the result" >&2
    exit 1
  fi
done

sha() { python3 -I -c 'import hashlib, sys; print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "$1"; }

# ---- native archives
ARTIFACT_INPUTS="$STAGE/artifact-inputs.jsonl"
: >"$ARTIFACT_INPUTS"
for target in $TARGETS; do
  os="${target%/*}" arch="${target#*/}" ext=""
  [ "$os" = windows ] && ext=".exe"
  name="wrongendpoint_${VERSION}_${os}_${arch}"
  dir="$STAGE/pkg/$name"
  mkdir -p "$dir"
  echo "building $name"
  GOOS="$os" GOARCH="$arch" go build -ldflags "$LDFLAGS" -o "$dir/wrongendpoint-server$ext" ./cmd/wrongendpoint-server
  GOOS="$os" GOARCH="$arch" go build -ldflags "$LDFLAGS" -o "$dir/wrongendpoint$ext" ./cmd/wrongendpoint
  cp LICENSE NOTICE THIRD_PARTY_NOTICES.md "$dir/"
  if [ "$os" = windows ]; then
    file="$name.zip"
    release_tool archive --format zip --epoch "$SOURCE_DATE_EPOCH" --prefix "$name/" --out "$OUT/$file" "$dir"
  else
    file="$name.tar.gz"
    release_tool archive --format tar.gz --epoch "$SOURCE_DATE_EPOCH" --prefix "$name/" --out "$OUT/$file" "$dir"
  fi
  printf '{"%s":{"binaries":{"wrongendpoint-server":"%s","wrongendpoint":"%s"}}}\n' "$file" \
    "$(sha "$dir/wrongendpoint-server$ext")" "$(sha "$dir/wrongendpoint$ext")" >>"$ARTIFACT_INPUTS"
done

# ---- Terraform provider (present once integrations/terraform is merged)
PROVIDER_SOURCE=absent
if [ -d integrations/terraform ]; then
  if [ -f integrations/terraform/go.mod ]; then
    provider_dir=integrations/terraform provider_pkg=.
  else
    provider_dir=. provider_pkg=./integrations/terraform
  fi
  PROVIDER_SOURCE=$(release_tool tree-hash integrations/terraform)
  for target in $TARGETS; do
    os="${target%/*}" arch="${target#*/}" ext=""
    [ "$os" = windows ] && ext=".exe"
    dir="$STAGE/provider/${os}_${arch}"
    mkdir -p "$dir"
    echo "building terraform-provider-wrongendpoint $os/$arch"
    (cd "$provider_dir" && GOOS="$os" GOARCH="$arch" go build -ldflags "-s -w" \
      -o "$dir/terraform-provider-wrongendpoint_v${PKG_VERSION}$ext" "$provider_pkg")
    release_tool archive --format zip --epoch "$SOURCE_DATE_EPOCH" \
      --out "$OUT/terraform-provider-wrongendpoint_${PKG_VERSION}_${os}_${arch}.zip" "$dir"
  done
fi

# ---- TypeScript SDK package
sh scripts/pack-sdk.sh "$VERSION" "$OUT" >/dev/null
SDK_SOURCE=$(release_tool tree-hash sdk/typescript/src)

# ---- OCI images from the archived Linux binaries
for arch in amd64 arm64; do
  ctx="$STAGE/oci-$arch/out"
  mkdir -p "$ctx"
  cp "$STAGE/pkg/wrongendpoint_${VERSION}_linux_${arch}/wrongendpoint-server" "$STAGE/pkg/wrongendpoint_${VERSION}_linux_${arch}/wrongendpoint" "$ctx/"
  echo "building image linux/$arch"
  docker buildx build ${WE_RELEASE_BUILDER:+--builder "$WE_RELEASE_BUILDER"} --quiet \
    --platform "linux/$arch" --provenance=false --sbom=false \
    --build-context "build=$STAGE/oci-$arch" \
    --build-arg "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH" \
    --label "org.opencontainers.image.version=$VERSION" --label "org.opencontainers.image.revision=$REVISION" \
    --output "type=oci,dest=$STAGE/oci-$arch.tar,rewrite-timestamp=true" -f Dockerfile . >/dev/null
done
IMAGE=$(release_tool oci-merge --epoch "$SOURCE_DATE_EPOCH" --ref "$VERSION" --out "$OUT/wrongendpoint_${VERSION}_oci.tar" "$STAGE/oci-amd64.tar" "$STAGE/oci-arm64.tar")

# ---- manifest and checksums
WE_R_VERSION=$VERSION WE_R_PKG_VERSION=$PKG_VERSION WE_R_RUNTIME=$RUNTIME_IMAGE WE_R_LDFLAGS=$LDFLAGS
WE_R_GO=$WE_RELEASE_GO WE_R_NODE=$WE_RELEASE_NODE WE_R_PNPM=$WE_RELEASE_PNPM WE_R_NPM=$WE_RELEASE_NPM
WE_R_BUILDKIT=$WE_RELEASE_BUILDKIT
WE_R_WEB=$WEB_DIGEST WE_R_PROVIDER=$PROVIDER_SOURCE WE_R_SDK=$SDK_SOURCE
export WE_R_VERSION WE_R_PKG_VERSION WE_R_RUNTIME WE_R_LDFLAGS WE_R_GO WE_R_NODE WE_R_PNPM WE_R_NPM \
  WE_R_BUILDKIT WE_R_WEB WE_R_PROVIDER WE_R_SDK
python3 -I - "$STAGE/inputs.json" "$ARTIFACT_INPUTS" "$IMAGE" <<'EOF'
import hashlib, json, os, sys
path, rows, image = sys.argv[1], sys.argv[2], json.loads(sys.argv[3])
e = os.environ
artifact_inputs = {}
for line in open(rows):
    artifact_inputs.update(json.loads(line))
artifact_inputs[f"wrongendpoint-sdk-{e['WE_R_PKG_VERSION']}.tgz"] = {"source_tree": e["WE_R_SDK"]}
image.update(layout=f"wrongendpoint_{e['WE_R_VERSION']}_oci.tar", runtime_image=e["WE_R_RUNTIME"],
             binaries_from="the linux archives (replacing the Dockerfile build stage)")
files = ["go.mod", "go.sum", "pnpm-lock.yaml", "Dockerfile", "api/openapi.yaml", "api/llms.txt",
         "sdk/typescript/src/generated/openapi.ts", "LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"]
json.dump({
    "image": image,
    "artifact_inputs": artifact_inputs,
    "build_inputs": {
        "go": e["WE_R_GO"], "node": e["WE_R_NODE"], "pnpm": e["WE_R_PNPM"], "npm": e["WE_R_NPM"],
        "buildkit": e["WE_R_BUILDKIT"], "ldflags": e["WE_R_LDFLAGS"], "cgo_enabled": "0", "goflags": "-trimpath",
        "web_dist": e["WE_R_WEB"], "provider_source": e["WE_R_PROVIDER"],
        "files": {n: hashlib.sha256(open(n, "rb").read()).hexdigest() for n in files},
    },
}, open(path, "w"))
EOF
release_tool manifest --dist "$OUT" --version "$VERSION" --revision "$REVISION" --dirty "$DIRTY" \
  --epoch "$SOURCE_DATE_EPOCH" --inputs "$STAGE/inputs.json"
echo "wrote:"
ls -1 "$OUT"
