#!/usr/bin/env bash
set -euo pipefail

version=${1:?provide a release version}
destination=${2:?provide an absolute output directory}
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ && "$destination" = /* ]]
cd "$(dirname "$0")"
mkdir -p "$destination"
destination=$(cd "$destination" && pwd)
for target in darwin_amd64 darwin_arm64 linux_amd64 linux_arm64 windows_amd64; do
  os=${target%_*}
  arch=${target#*_}
  stage=$(mktemp -d)
  trap 'rm -rf "$stage"' EXIT
  name="terraform-provider-wrongendpoint_v${version}"
  if [[ "$os" = windows ]]; then name+=".exe"; fi
  GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$version" -o "$stage/$name" .
  cp ../../LICENSE ../../NOTICE "$stage/"
  TZ=UTC touch -t 198001010000 "$stage/$name" "$stage/LICENSE" "$stage/NOTICE"
  (cd "$stage" && zip -X "$destination/terraform-provider-wrongendpoint_${version}_${target}.zip" "$name" LICENSE NOTICE)
  rm -rf "$stage"
  trap - EXIT
done
