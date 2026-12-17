#!/usr/bin/env python3
"""Verify HTTP Range support, cache policy and parallel download speed."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import http.client
import json
import math
from pathlib import Path
import re
import ssl
import sys
import time
from urllib.parse import quote, urljoin, urlsplit

DEFAULT_MIRROR = "https://cndbgo.cn"
DEFAULT_CDN = "https://dl.cndbgo.cn"
DEFAULT_BENCHMARK = "pkgs/dm8/dm8-linux-amd64.iso"
DEFAULT_MIN_MIB_PER_SEC = 1.0
SCRIPT_FILE = globals().get("__file__", "<stdin>")
ROOT = Path.cwd() if SCRIPT_FILE == "<stdin>" else Path(SCRIPT_FILE).resolve().parents[1]
R2_MANIFEST = ROOT / "server/r2-objects.json"
# Keep standalone copies usable on test hosts. The build gate checks this against the manifest.
STANDALONE_OBJECTS = (
    "dist/cndbgo-linux-amd64",
    "dist/cndbgo-linux-arm64",
    "pkgs/dm8/dm8-linux-amd64.iso",
    "pkgs/dm8/dm8-linux-arm64.iso",
    "pkgs/kingbase/kingbase-v9-oracle-linux-amd64.rpm",
    "pkgs/kingbase/kingbase-v9-oracle-linux-arm64.rpm",
    "pkgs/kingbase/kingbase-v9-oracle-linux-amd64.deb",
    "pkgs/kingbase/kingbase-v9-oracle-linux-arm64.deb",
    "pkgs/vastbase/vastbase-linux-amd64.tar.gz",
    "pkgs/vastbase/vastbase-linux-arm64.tar.gz",
    "pkgs/highgo/highgo-enterprise-linux-amd64.bin",
    "pkgs/highgo/highgo-enterprise-linux-arm64.bin",
)
MIB = 1024 * 1024
MANIFEST_LIMIT = 8 * MIB
HEADERS = {"User-Agent": "cndbgo/0.2.0", "Accept-Encoding": "identity"}
REDIRECTS = (301, 302, 303, 307, 308)
TRANSIENT_STATUSES = (408, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525)
REQUEST_ATTEMPTS = 5


class VerificationError(Exception):
    pass


class RetryableRequestError(Exception):
    pass


def http_url(value, *, base=False):
    parsed = urlsplit(value)
    if (parsed.scheme not in ("http", "https") or not parsed.hostname
            or parsed.username is not None or parsed.password is not None or parsed.fragment
            or (base and parsed.query) or any(c.isspace() or ord(c) < 32 for c in value)):
        raise VerificationError("invalid HTTP(S) URL")
    return parsed


def object_path(value):
    if (not isinstance(value, str) or not value.startswith(("dist/", "pkgs/"))
            or any(part in ("", ".", "..") for part in value.split("/"))):
        raise VerificationError("invalid distribution object path")
    return value


def cache_directives(headers):
    return {item.strip().lower() for value in headers.get_all("Cache-Control", [])
            for item in value.split(",")}


def load_r2_paths(filename):
    try:
        objects = json.loads(filename.read_text(encoding="utf-8"))["objects"]
    except FileNotFoundError:
        if filename == R2_MANIFEST:
            return list(STANDALONE_OBJECTS)
        raise VerificationError("R2 manifest file is missing") from None
    except (KeyError, OSError, ValueError, TypeError):
        raise VerificationError("invalid R2 manifest") from None
    if not isinstance(objects, list) or not objects:
        raise VerificationError("R2 manifest must contain a non-empty objects list")
    paths = [object_path(item) for item in objects]
    if len(paths) != len(set(paths)):
        raise VerificationError("duplicate paths in R2 manifest")
    return paths


def request(url, context, label, consume, byte_range=None):
    parsed = http_url(url)
    headers = HEADERS if byte_range is None else {**HEADERS, "Range": f"bytes={byte_range[0]}-{byte_range[1]}"}
    connect = http.client.HTTPSConnection if parsed.scheme == "https" else http.client.HTTPConnection
    options = {"context": context} if parsed.scheme == "https" else {}
    target = parsed.path or "/"
    if parsed.query:
        target += "?" + parsed.query
    for attempt in range(REQUEST_ATTEMPTS):
        try:
            connection = connect(parsed.hostname, parsed.port, timeout=15, **options)
            try:
                connection.request("GET", target, headers=headers)
                with connection.getresponse() as response:
                    if response.status in TRANSIENT_STATUSES:
                        raise RetryableRequestError(f"HTTP {response.status}")
                    return consume(response)
            finally:
                connection.close()
        except (OSError, http.client.HTTPException, RetryableRequestError) as error:
            if attempt + 1 == REQUEST_ATTEMPTS:
                reason = str(error) if isinstance(error, RetryableRequestError) else type(error).__name__
                raise VerificationError(f"{label}: HTTP request failed after {REQUEST_ATTEMPTS} attempts ({reason})") from None
        except ValueError as error:
            raise VerificationError(f"{label}: HTTP request failed ({type(error).__name__})") from None
        time.sleep(0.5 * (attempt + 1))


def check_range(response, label, start, end, expected_total=None):
    if response.status != 206:
        raise VerificationError(f"{label}: expected HTTP 206, got HTTP {response.status}")
    match = re.fullmatch(r"bytes ([0-9]+)-([0-9]+)/([0-9]+)", response.getheader("Content-Range", ""))
    if match:
        actual_start, actual_end, total = map(int, match.groups())
        if (actual_start, actual_end) != (start, end) or total <= end or expected_total not in (None, total):
            match = None
    if not match:
        raise VerificationError(f"{label}: invalid Content-Range for bytes {start}-{end}")
    if response.getheader("Content-Encoding", "").strip().lower() not in ("", "identity"):
        raise VerificationError(f"{label}: expected identity Content-Encoding")
    if "no-store" not in cache_directives(response.headers):
        raise VerificationError(f"{label}: Cache-Control is missing no-store")
    return total


def verify_object(mirror, expected_cdn, path, context):
    suffix = "/" + quote(path, safe="/")
    url = mirror + suffix
    expected = expected_cdn + suffix if expected_cdn else None

    def read_probe(response):
        location = response.getheader("Location")
        if expected and hop == 0:
            if response.status != 302:
                raise VerificationError(f"{path}: expected the CDN HTTP 302, got HTTP {response.status}")
            if location != expected:
                raise VerificationError(f"{path}: HTTP 302 Location does not match {expected}")
        if response.status in REDIRECTS and (not expected or hop == 0) and location:
            target = urljoin(url, location)
            if http_url(url).scheme == "https" and http_url(target).scheme != "https":
                raise VerificationError(f"{path}: HTTPS redirect must keep HTTPS")
            return target, None
        total = check_range(response, path, 0, 63)
        received = len(response.read(65))
        if received < 64:
            raise RetryableRequestError(f"incomplete read: expected 64 bytes, received {received}")
        if received > 64:
            raise VerificationError(f"{path}: expected a 64-byte probe body")
        return url, total

    for hop in range(10):
        url, total = request(url, context, path, read_probe, (0, 63))
        if total is not None:
            return url, total
    raise VerificationError(f"{path}: too many redirects")


def published_objects(data):
    try:
        packages = json.loads(data)["packages"]
        if not isinstance(packages, list):
            raise TypeError
        return [object_path(package["path"]) for package in packages if package["size"] is not None]
    except (KeyError, ValueError, TypeError):
        raise VerificationError("manifest.json: invalid packages list") from None


def benchmark(url, path, total, context, workers, chunk_mib, chunks, minimum):
    chunk_size = chunk_mib * MIB
    count = min(chunks, (total + chunk_size - 1) // chunk_size)
    started = time.monotonic()
    # Leave time to measure below-threshold transfers while bounding trickle reads.
    sampled_mib = min(total, count * chunk_size) / MIB
    deadline = started + (max(60, 3 * sampled_mib / minimum) if minimum else 180)

    def fetch(index):
        start = index * chunk_size
        end = min(start + chunk_size, total) - 1
        label = f"{path} bytes={start}-{end}"
        size = end - start + 1

        def read_chunk(response):
            check_range(response, label, start, end, total)
            read = getattr(response, "read1", None) or response.read
            received = 0
            while True:
                data = read(min(size + 1 - received, 64 * 1024))
                if not data:
                    break
                received += len(data)
                if received > size:
                    break
                if time.monotonic() >= deadline:
                    raise VerificationError(f"{label}: transfer exceeded the benchmark time limit")
            if received < size:
                raise RetryableRequestError(f"incomplete read: expected {size} bytes, received {received}")
            if received > size:
                raise VerificationError(f"{label}: expected {size} bytes, received {received}")
            return received

        return request(url, context, label, read_chunk, (start, end))

    with ThreadPoolExecutor(max_workers=workers) as pool:
        received = sum(pool.map(fetch, range(count)))
    elapsed = time.monotonic() - started
    rate = received / MIB / elapsed
    if rate < minimum:
        raise VerificationError(f"{path}: throughput {rate:.2f} MiB/s is below {minimum:g} MiB/s")
    return {"path": path, "workers": workers, "chunks": count, "bytes": received,
            "seconds": elapsed, "mib_per_sec": rate}


def verify(mirror=DEFAULT_MIRROR, expected_cdn=DEFAULT_CDN, r2_manifest=R2_MANIFEST, *,
           all_published=False, benchmark_path=DEFAULT_BENCHMARK, workers=24,
           chunk_mib=4, chunks=24, min_mib_per_sec=DEFAULT_MIN_MIB_PER_SEC, skip_benchmark=False):
    if (min(workers, chunk_mib, chunks) < 1 or not math.isfinite(min_mib_per_sec) or min_mib_per_sec < 0):
        raise VerificationError("workers, chunk-mib and chunks must be positive, and minimum speed must be finite and nonnegative")
    mirror, expected_cdn = mirror.rstrip("/"), expected_cdn.rstrip("/")
    http_url(mirror, base=True)
    if expected_cdn:
        http_url(expected_cdn, base=True)
    r2_paths = load_r2_paths(r2_manifest)
    paths = dict.fromkeys(r2_paths)
    context = ssl.create_default_context()
    context.set_alpn_protocols(["http/1.1"])

    def read_metadata(response):
        if response.status != 200:
            raise VerificationError(f"{name}: expected HTTP 200, got HTTP {response.status}")
        if not cache_directives(response.headers).intersection(("no-cache", "no-store")):
            raise VerificationError(f"{name}: Cache-Control is missing no-cache or no-store")
        if all_published and name == "manifest.json":
            length = response.length
            data = response.read(MANIFEST_LIMIT + 1)
            if len(data) > MANIFEST_LIMIT:
                raise VerificationError("manifest.json: size exceeds the download limit")
            if length is not None and len(data) < length:
                raise RetryableRequestError("incomplete read: manifest.json ended before its Content-Length")
            return published_objects(data)
        return ()

    for name in ("get", "manifest.json"):
        paths.update(dict.fromkeys(request(f"{mirror}/{name}", context, name, read_metadata)))
    if not skip_benchmark:
        paths[object_path(benchmark_path)] = None
    results = {}
    for path in paths:
        url, total = verify_object(mirror, expected_cdn if path in r2_paths else "", path, context)
        results[path] = {"status": 206, "size": total}
        if path == benchmark_path:
            benchmark_url, benchmark_total = url, total
    result = {"passed": True, "objects": results}
    if not skip_benchmark:
        result["benchmark"] = benchmark(benchmark_url, benchmark_path, benchmark_total, context,
                                        workers, chunk_mib, chunks, min_mib_per_sec)
    return result


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mirror", default=DEFAULT_MIRROR)
    parser.add_argument("--expected-cdn", default=DEFAULT_CDN)
    parser.add_argument("--r2-manifest", type=Path, default=R2_MANIFEST)
    parser.add_argument("--all-published", action="store_true")
    parser.add_argument("--benchmark-path", default=DEFAULT_BENCHMARK)
    parser.add_argument("--workers", type=int, default=24)
    parser.add_argument("--chunk-mib", type=int, default=4)
    parser.add_argument("--chunks", type=int, default=24)
    parser.add_argument("--min-mib-per-sec", type=float, default=DEFAULT_MIN_MIB_PER_SEC)
    parser.add_argument("--skip-benchmark", action="store_true")
    parser.add_argument("--json", action="store_true", dest="as_json")
    args = parser.parse_args(argv)
    options = vars(args)
    as_json = options.pop("as_json")
    try:
        result = verify(**options)
    except (VerificationError, OSError, ValueError) as error:
        if as_json:
            print(json.dumps({"passed": False, "error": str(error)}, ensure_ascii=False))
        else:
            print(f"Download verification failed: {error}", file=sys.stderr)
        return 1
    if as_json:
        print(json.dumps(result, ensure_ascii=False))
    else:
        print(f"HTTP 206 and no-store verified for {len(result['objects'])} objects")
        if "benchmark" in result:
            speed = result["benchmark"]
            print(f"{speed['mib_per_sec']:.2f} MiB/s ({speed['bytes'] / MIB:.2f} MiB, "
                  f"{speed['chunks']} chunks, up to {speed['workers']} connections)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
