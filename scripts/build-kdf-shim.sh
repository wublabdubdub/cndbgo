#!/usr/bin/env bash
set -euo pipefail
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
fail() { printf '[cndbgo] %s\n' "$*" >&2; exit 1; }

compiler=${CC:-$(command -v gcc || command -v cc)} || fail '未找到 C 编译器'
target=$("$compiler" -dumpmachine)
case "$target" in
    x86_64*-linux|x86_64*-linux-gnu*) arch=amd64 ;;
    aarch64*-linux|aarch64*-linux-gnu*) arch=arm64 ;;
    loongarch64*-linux|loongarch64*-linux-gnu*) arch=loongarch64 ;;
    *) fail "需要面向 Linux glibc 的 C 编译器（当前目标 $target）" ;;
esac

assets=$root/assets
candidate=$(mktemp "$assets/.libkdf-shim.XXXXXXXX")
trap 'rm -f -- "$candidate"' EXIT
"$compiler" -std=c99 -O2 -Wall -Wextra -fPIC -shared -pthread \
    -Wl,--version-script="$assets/openssl_kdf_shim.map" -Wl,-z,defs \
    -o "$candidate" "$assets/openssl_kdf_shim.c" -ldl
chmod 0755 "$candidate"
output=$assets/libkdf_shim-linux-$arch.so
mv -f -- "$candidate" "$output"
printf '已生成 %s\n' "$output"
