#!/bin/sh
# Build static binaries for every supported system into dist/.
# Usage: scripts/build.sh [version]
set -eu
cd "$(dirname "$0")/.."
version="${1:-dev}"
pkg=github.com/JoanathanPS/swindle/internal
flags="-s -w -X $pkg/coordinator.Version=$version -X $pkg/agent.Version=$version"
rm -rf dist
mkdir dist
for target in windows/amd64 darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os="${target%/*}" arch="${target#*/}" ext=""
  [ "$os" = windows ] && ext=.exe
  for cmd in workpool-server workpool-agent; do
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "$flags" -o "dist/$cmd-$os-$arch$ext" "./cmd/$cmd"
  done
  echo "built $target"
done
(cd dist && sha256sum -- * > SHA256SUMS)
