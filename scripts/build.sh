#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p bin
if [ "$#" -eq 0 ]; then
    set -- linux/amd64 linux/arm64 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64
fi
for build_target in "$@"; do
    case "$build_target" in
        linux/amd64|linux/arm64|windows/amd64|windows/arm64|darwin/amd64|darwin/arm64) ;;
        *) printf 'Unsupported build target: %s\n' "$build_target" >&2; exit 1 ;;
    esac
    target_os=${build_target%/*}
    target_arch=${build_target#*/}
    target_suffix=
    if [ "$target_os" = windows ]; then target_suffix=.exe; fi
    CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" go build \
        -trimpath -ldflags '-s -w' \
        -o "bin/osstunnel-${target_os}-${target_arch}${target_suffix}" ./cmd/osstunnel
done
