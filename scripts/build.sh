#!/bin/sh
# Static builds into dist/: chatmesh-<version>-<os>-<arch>.
# Version: $VERSION, else `git describe`, else the VERSION file, else "dev".
# Usage: scripts/build.sh [os/arch ...]
#   (default: linux/amd64 linux/arm64 darwin/amd64 darwin/arm64)
# Writes dist/SHA256SUMS for the binaries of this version.
set -eu
cd "$(dirname "$0")/.."
GO=${GO:-go}
command -v "$GO" >/dev/null 2>&1 || GO=$HOME/.local/opt/go/bin/go

version=${VERSION:-}
if [ -z "$version" ]; then
  version=$(git describe --tags --always --dirty 2>/dev/null || true)
fi
if [ -z "$version" ] && [ -f VERSION ]; then
  version=$(tr -d ' \n' < VERSION)
fi
[ -n "$version" ] || version=dev

targets=${*:-"linux/amd64 linux/arm64 darwin/amd64 darwin/arm64"}
mkdir -p dist
for t in $targets; do
  os=${t%/*}
  arch=${t#*/}
  out=dist/chatmesh-$version-$os-$arch
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch "$GO" build -trimpath \
    -ldflags "-s -w -X github.com/ChatArch/ChatMesh/internal/cli.Version=$version" \
    -o "$out" ./cmd/chatmesh
  echo "$out"
done
(
  cd dist
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum chatmesh-"$version"-* > SHA256SUMS
  else
    shasum -a 256 chatmesh-"$version"-* > SHA256SUMS
  fi
)
echo dist/SHA256SUMS
