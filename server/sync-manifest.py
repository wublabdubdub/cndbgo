#!/usr/bin/env python3
"""将已配置介质的实际文件大小和 SHA256 写入分发清单。"""

import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import sys
import tempfile
from urllib.parse import urlsplit


ENGINES = {"dm8": ("dm8",), "kingbase": ("v9", "v8"),
           "vastbase": ("v3.0", "v2.2"), "highgo": ("v9.0", "v4.5")}
ARCHES = {"amd64", "arm64", "loongarch64", "sw64"}
FORMATS = {"iso", "tar.gz", "tar.bz2", "rpm", "deb", "bin"}
MODES = {"oracle", "mysql", "pg", "sqlserver", "native"}
HIGHGO_EDITIONS = {"v9.0": "enterprise", "v4.5": "see"}
SHA256 = re.compile(r"[0-9a-f]{64}")
ABI = re.compile(r"[0-9]+(?:\.[0-9]+)*")


def relative_path(value):
    if not isinstance(value, str) or not re.fullmatch(r"[-A-Za-z0-9_./]+", value):
        raise ValueError("清单中的介质路径无效")
    path = PurePosixPath(value)
    if str(path) != value or len(path.parts) < 2 or path.parts[0] != "pkgs" or ".." in path.parts:
        raise ValueError("清单中的介质路径必须是 pkgs 下的规范相对路径")
    return path


def validate_manifest(manifest):
    if not isinstance(manifest, dict) or type(manifest.get("schema")) is not int or manifest["schema"] != 1:
        raise ValueError("不支持的清单版本")
    entries, licenses = manifest.get("packages"), manifest.get("licenses")
    if not isinstance(entries, list) or not isinstance(licenses, dict):
        raise ValueError("清单缺少 packages 或 licenses")
    for db in ENGINES:
        url = licenses.get(db)
        parts = urlsplit(url) if isinstance(url, str) else None
        if not parts or parts.scheme != "https" or not parts.hostname:
            raise ValueError(f"{db} 缺少 HTTPS 授权入口")
    seen = set()
    for entry in entries:
        if not isinstance(entry, dict):
            raise ValueError("清单介质记录无效")
        path = relative_path(entry.get("path"))
        db, arch = entry.get("engine"), entry.get("arch")
        if db not in ENGINES or arch not in ARCHES or path in seen:
            raise ValueError(f"清单介质记录无效或路径重复 {path}")
        seen.add(path)
        kind = entry.get("format", entry.get("kind"))
        if kind not in FORMATS or entry.get("kind", kind) != kind:
            raise ValueError(f"清单介质格式无效 {path}")
        edition = entry.get("edition", "enterprise")
        if kind == "bin" and (db != "highgo" or entry.get("edition") != "enterprise"):
            raise ValueError(f"BIN 介质仅用于瀚高企业版 {path}")
        if edition not in ("enterprise", "see") or entry.get("os", "linux") != "linux":
            raise ValueError(f"清单介质系统或版本类型无效 {path}")
        major = entry.get("major")
        if "major" in entry and (major not in ENGINES[db] or
                db == "highgo" and "edition" in entry and HIGHGO_EDITIONS[major] != edition):
            raise ValueError(f"清单大版本无效 {path}")
        version = entry.get("version", "")
        if not isinstance(version, str) or version and not version.isprintable():
            raise ValueError(f"清单版本无效 {path}")
        modes = entry.get("modes", [])
        if not isinstance(modes, list) or any(not isinstance(mode, str) or mode not in MODES for mode in modes):
            raise ValueError(f"清单兼容模式无效 {path}")
        rules = entry.get("match")
        if not isinstance(rules, dict) or set(rules) - {"exact", "family", "generic"}:
            raise ValueError(f"清单匹配规则无效 {path}")
        for key in ("exact", "family"):
            values = rules.get(key, [])
            if not isinstance(values, list) or any(not isinstance(value, str) for value in values):
                raise ValueError(f"清单匹配规则类型无效 {path}")
        if (type(rules.get("generic", False)) is not bool or type(entry.get("priority", 0)) is not int or
                type(entry.get("license_required", False)) is not bool):
            raise ValueError(f"清单优先级、License 要求或匹配规则无效 {path}")
        for key in ("ssl_abi", "min_glibc"):
            value = entry.get(key)
            if value is not None and (not isinstance(value, str) or not ABI.fullmatch(value)):
                raise ValueError(f"清单 ABI 字段无效 {path}")
        size, digest = entry.get("size"), entry.get("sha256")
        if ("size" not in entry or "sha256" not in entry or (size is None) != (digest is None) or
                size is not None and (type(size) is not int or size < 1 or not isinstance(digest, str) or
                                      not SHA256.fullmatch(digest))):
            raise ValueError(f"清单大小或 SHA256 无效 {path}")
        entry["format"] = kind
    return manifest


def sha256_file(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def write_json(path, data):
    pending = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(path.parent), prefix=".cndbgo-", delete=False,
                                         mode="w", encoding="utf-8", newline="\n") as stream:
            pending = Path(stream.name)
            json.dump(data, stream, ensure_ascii=False, indent=2)
            stream.write("\n")
            stream.flush()
            os.fsync(stream.fileno())
        pending.chmod(0o644)
        pending.replace(path)
    finally:
        if pending is not None and pending.exists():
            pending.unlink()


def sync(site, require_all):
    path = site / "manifest.json"
    with path.open(encoding="utf-8") as stream:
        manifest = validate_manifest(json.load(stream))
    present, missing = 0, 0
    entries = {entry["path"]: entry for entry in manifest["packages"]}
    for locator, entry in entries.items():
        current = site / relative_path(locator)
        try:
            current.resolve().relative_to(site)
            if current.is_symlink():
                raise ValueError()
        except (ValueError, RuntimeError):
            raise ValueError(f"介质路径超出站点目录 {locator}") from None
        if not current.is_file():
            entry.update(size=None, sha256=None)
            print(f"待提供 {locator}")
            missing += 1
            continue
        before = current.stat()
        if before.st_size < 1:
            raise ValueError(f"介质不能为空 {locator}")
        digest = sha256_file(current)
        after = current.stat()
        if (before.st_ino, before.st_size, before.st_mtime_ns) != (after.st_ino, after.st_size, after.st_mtime_ns):
            raise ValueError(f"扫描期间介质发生变化 {locator}")
        entry.update(size=after.st_size, sha256=digest)
        print(f"已同步 {locator}  {after.st_size} 字节")
        present += 1
    for current in sorted((site / "pkgs").rglob("*")):
        if current.is_file() and current.relative_to(site).as_posix() not in entries:
            print(f"清单未登记 {current.relative_to(site)}", file=sys.stderr)
    if require_all and missing:
        raise ValueError(f"缺少 {missing} 个介质，保留原清单")
    write_json(path, manifest)
    print(f"已发布 {present} 项，待提供 {missing} 项")


def main():
    parser = argparse.ArgumentParser(prog="sync-manifest.py", add_help=False)
    parser.add_argument("-h", "--help", action="store_true")
    parser.add_argument("--www", type=Path, default=Path(__file__).resolve().parent / "www")
    parser.add_argument("--require-all", action="store_true")
    try:
        args = parser.parse_args()
        if args.help:
            print("用法：sync-manifest.py [--www 站点目录] [--require-all]\n"
                  "扫描 pkgs 并更新清单。--require-all 要求全部介质就绪。")
            return 0
        sync(args.www.resolve(), args.require_all)
    except (OSError, ValueError, TypeError) as failure:
        print(f"同步失败：{failure}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
