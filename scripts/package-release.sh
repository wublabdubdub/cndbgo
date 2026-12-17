#!/usr/bin/env bash
set -euo pipefail
umask 022
cd -- "$(dirname -- "$0")/.."

tool_storage=${CNDBGO_GO_TOOL_STORAGE:-}
if [[ -n "$tool_storage" && -f "$tool_storage/go/bin/go" && -x "$tool_storage/go/bin/go" ]]; then
    export PATH="$tool_storage/go/bin:$PATH"
fi
command -v go >/dev/null 2>&1 || { printf '未找到 Go 工具链\n' >&2; exit 1; }

GOTMPDIR=$(mktemp -d "$PWD/.gotmp.XXXXXXXX")
stage='' host_stage=''
cleanup() {
    [[ -z "$stage" ]] || rm -rf -- "$stage"
    [[ -z "$host_stage" ]] || rm -rf -- "$host_stage"
    rm -rf -- "$GOTMPDIR"
}
trap cleanup EXIT
export GOCACHE="$PWD/.gocache" GOTMPDIR TMPDIR="$GOTMPDIR" PYTHONDONTWRITEBYTECODE=1
export CGO_ENABLED=0 GOTOOLCHAIN=local
# Keep Go's optional telemetry files in the build workspace.
export TEST_TELEMETRY_DIR="$GOTMPDIR/telemetry" XDG_CONFIG_HOME="$GOTMPDIR/config"
mkdir -p -- "$GOCACHE" bin server/www/dist
unset GOOS GOARCH GOFLAGS

go test ./internal/core -run 'TestDefaultDownloaderTransport|TestParallel|TestDefault24Ranges|TestDownloadWorkerBounds|TestSequentialFallback'
PYTHONDONTWRITEBYTECODE=1 python3 -B -m unittest tests/test_download_guard.py

checksum() {
    local path=$1 result
    if command -v sha256sum >/dev/null 2>&1; then
        result=$(sha256sum < "$path")
        printf '%s' "${result%% *}"
    elif command -v shasum >/dev/null 2>&1; then
        result=$(shasum -a 256 < "$path")
        printf '%s' "${result%% *}"
    else
        result=$(openssl dgst -sha256 < "$path")
        printf '%s' "${result##* }"
    fi
}

dist=server/www/dist
stage=$(mktemp -d "$dist/.build.XXXXXXXX")
host_stage=$(mktemp -d "bin/.build.XXXXXXXX")
for arch in amd64 arm64; do
    name=cndbgo-linux-$arch
    GOOS=linux GOARCH=$arch go build -trimpath -ldflags="-s -w" -o "$stage/$name" ./cmd/cndbgo
    digest=$(checksum "$stage/$name")
    [[ "$digest" =~ ^[0-9a-f]{64}$ ]] || { printf 'SHA256 计算失败 %s\n' "$name" >&2; exit 1; }
    printf '%s  %s\n' "$digest" "$name" > "$stage/$name.sha256"
done
go build -trimpath -ldflags="-s -w" -o "$host_stage/cndbgo" ./cmd/cndbgo
for arch in amd64 arm64; do
    name=cndbgo-linux-$arch
    mv -f -- "$stage/$name" "$stage/$name.sha256" "$dist/"
    printf '已生成 %s 和 %s.sha256\n' "$dist/$name" "$name"
done
mv -f -- "$host_stage/cndbgo" bin/cndbgo
printf '已生成 bin/cndbgo\n'
