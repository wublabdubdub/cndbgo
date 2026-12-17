#!/usr/bin/env bash
set -eo pipefail

fail() { printf '  ✕ %s\n' "$*" >&2; exit 1; }
usage() {
    printf '%s\n' '用法' '  bash ./install.sh cli [--root 目录]' '  bash ./install.sh <数据库...|all> [--root 目录] [安装选项]'
}

BUNDLE_DIR=$(CDPATH='' cd "$(dirname "$0")" && pwd) || fail '无法定位离线包'
arch='@ARCH@'
dbs=(@DATABASES@)
defaults=(@DEFAULTS@)
case "${1:-}" in
    '') usage; exit 2 ;;
    -h|--help) usage; exit 0 ;;
esac

[[ "$(uname -s)" == Linux ]] || fail '离线安装需要 Linux'
case "$(uname -m)" in
    x86_64|amd64) machine=amd64 ;;
    aarch64|arm64) machine=arm64 ;;
    *) fail '本机 CPU 架构没有对应的离线包' ;;
esac
[[ "$machine" == "$arch" ]] || fail "本机架构 $machine 与离线包架构 $arch 不一致"

name="cndbgo-linux-$arch"
binary="$BUNDLE_DIR/dist/$name"
[[ -f "$binary" && -x "$binary" && -f "$binary.sha256" ]] || fail "缺少 $name 或校验文件"
checksum=$(<"$binary.sha256")
[[ "$checksum" != *$'\n'* ]] || fail 'SHA256 校验文件应只有一条记录'
read -r expected filename extra <<< "$checksum"
[[ "$expected" =~ ^[a-f0-9]{64}$ && "$filename" == "$name" && -z "$extra" ]] || fail 'SHA256 校验文件无效'
if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum < "$binary")
elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 < "$binary")
else
    fail '缺少 sha256sum 或 shasum'
fi
[[ "${actual%% *}" == "$expected" ]] || fail "$name SHA256 校验失败"

root_args=() install_args=() cli=no preview=no
if [[ "$1" == cli ]]; then
    cli=yes
    shift
elif [[ "$1" == all ]]; then
    install_args+=("${dbs[@]}")
    shift
fi
while [[ $# -gt 0 ]]; do
    case "$1" in
        --root)
            [[ -n "${2:-}" && "$2" != -* ]] || fail '--root 缺少目录'
            root_args=("$1" "$2")
            shift
            ;;
        --root=*) root_args=("$1") ;;
        --local-dir|--local-dir=*) fail '安装目录由当前离线包指定' ;;
        --dry-run|-h|--help) preview=yes; install_args+=("$1") ;;
        *) install_args+=("$1") ;;
    esac
    shift
done

# The CLI uses its existing sudo environment allowlist for production writes.
# An explicit installation root is handled by the CLI without privilege elevation.
if [[ "$cli" == yes ]]; then
    exec "$binary" "${root_args[@]}" install --local-dir "$BUNDLE_DIR" cli "${install_args[@]}"
fi
if [[ "$preview" == no ]]; then
    "$binary" "${root_args[@]}" install --local-dir "$BUNDLE_DIR" cli
fi
exec "$binary" "${root_args[@]}" install --local-dir "$BUNDLE_DIR" "${defaults[@]}" "${install_args[@]}"
