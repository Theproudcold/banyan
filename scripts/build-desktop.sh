#!/usr/bin/env bash
set -euo pipefail

target=${1:-all}
case "$target" in
    all|windows|darwin|linux|windows/amd64|darwin/arm64|darwin/amd64|linux/amd64|linux/arm64) ;;
    *) printf '未知构建目标：%s\n' "$target" >&2; exit 2 ;;
esac
if (( $# > 1 )); then
    printf '用法：bash scripts/build-desktop.sh [目标]\n' >&2
    exit 2
fi
if [[ -n "${VERSION:-}" && ! "$VERSION" =~ ^[a-zA-Z0-9][a-zA-Z0-9._+-]*$ ]]; then
    printf '无效版本号：%s\n' "$VERSION" >&2
    exit 2
fi

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
mkdir -p -- "$root/bin"
cd -- "$root/desktop"

build() {
    local platform=$1 output=$2 flags=$3
    local os_name=${platform%/*} architecture=${platform#*/}
    if [[ $target != all && $target != "$os_name" && $target != "$platform" ]]; then
        return
    fi
    if [[ -n "${VERSION:-}" ]]; then
        flags+=" -X banyan/internal/version.Version=$VERSION"
    fi
    printf '正在构建 %s\n' "$platform"
    CGO_ENABLED=0 GOOS=$os_name GOARCH=$architecture go build -trimpath -ldflags "$flags" -o "$root/bin/$output" .
    printf '已生成 %s\n' "$root/bin/$output"
}

build windows/amd64 banyan-desktop.exe '-s -w -H=windowsgui'
build darwin/arm64 banyan-desktop-darwin-arm64 '-s -w'
build darwin/amd64 banyan-desktop-darwin-amd64 '-s -w'
build linux/amd64 banyan-desktop-linux-amd64 '-s -w'
build linux/arm64 banyan-desktop-linux-arm64 '-s -w'
