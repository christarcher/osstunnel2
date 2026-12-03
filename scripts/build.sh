#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p bin
for build_target in linux/amd64 linux/arm64 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64; do
    target_os=${build_target%/*}
    target_arch=${build_target#*/}
    target_suffix=
    if [ "$target_os" = windows ]; then target_suffix=.exe; fi
    CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" go build \
        -trimpath -ldflags '-s -w' \
        -o "bin/osstunnel-${target_os}-${target_arch}${target_suffix}" ./cmd/osstunnel
done
