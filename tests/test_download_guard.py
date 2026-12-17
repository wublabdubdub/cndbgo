import ast
import contextlib
from datetime import datetime, timezone
import errno
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import io
import itertools
import json
import os
from pathlib import Path
import re
import socket
import ssl
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch
from urllib.parse import parse_qs, quote, unquote, urlsplit
from xml.etree import ElementTree as ET
from xml.sax.saxutils import escape

ROOT = Path(__file__).resolve().parents[1]


def load_script(name, path):
    spec = importlib.util.spec_from_file_location(name, ROOT / path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


publish = load_script("publish_r2", "server/publish-r2.py")
speed = load_script("verify_download_speed", "scripts/verify-download-speed.py")
cloud = load_script("download_guard_cloud", "scripts/cloud-release-test.py")
PORTS = itertools.count(19000)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_args):
        pass

    def send(self, status, body=b"", **headers):
        self.send_response(status)
        headers.setdefault("Content-Length", str(len(body)))
        for name, value in headers.items():
            self.send_header(name, value)
        self.end_headers()
        if self.command != "HEAD":
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass


@contextlib.contextmanager
def loopback(handler):
    class Server(ThreadingHTTPServer):
        request_queue_size = 64

    server = Server(("127.0.0.1", 0), handler, bind_and_activate=False)
    with contextlib.ExitStack() as stack:
        stack.callback(server.server_close)
        try:
            server.server_bind()
        except OSError as error:
            if error.errno not in (errno.EACCES, errno.EPERM):
                raise
            # Use the same HTTP client and threaded request handler in a sandbox that blocks bind.
            port = next(PORTS)
            create_connection = socket.create_connection

            class PipeSocket(socket.socket):
                def setsockopt(self, level, name, value):
                    if (level, name) != (socket.IPPROTO_TCP, socket.TCP_NODELAY):
                        super().setsockopt(level, name, value)

            def connect(address, timeout=None, *args, **kwargs):
                if address != ("127.0.0.1", port):
                    return create_connection(address, timeout, *args, **kwargs)
                client, peer = socket.socketpair()
                client = PipeSocket(fileno=client.detach())
                client.settimeout(timeout)
                server.process_request(peer, ("127.0.0.1", 0))
                return client

            stack.enter_context(patch.object(socket, "create_connection", connect))
        else:
            server.server_activate()
            port = server.server_port
            thread = threading.Thread(target=server.serve_forever, args=(0.01,))
            thread.start()
            stack.callback(thread.join)
            stack.callback(server.shutdown)
        yield f"http://127.0.0.1:{port}"


class StaticChecks(unittest.TestCase):
    def test_speed_verifier_accepts_python36_syntax(self):
        script = ROOT / "scripts/verify-download-speed.py"
        ast.parse(script.read_text(encoding="utf-8"), filename=str(script), feature_version=(3, 6))

    def test_catalog_and_caddy_agree(self):
        keys = publish.catalog_paths()
        packages = json.loads((ROOT / "server/www/manifest.json").read_text())["packages"]
        self.assertTrue({key for key in keys if key.startswith("pkgs/")} <= {row["path"] for row in packages})
        self.assertCountEqual(keys, speed.STANDALONE_OBJECTS)
        config = (ROOT / "server/Caddyfile").read_text()
        foreground, upstream = config.split("\n:9086 {")
        self.assertIn("vars cndbgo_cdn \"{$CNDBGO_CDN:https://dl.cndbgo.cn}\"", foreground)
        self.assertIn('not vars cndbgo_cdn "off" ""', foreground)
        self.assertIn("not header User-Agent Wget/*", foreground)
        self.assertRegex(foreground, r'handle @r2\s*\{\s*header Cache-Control "no-store"\s*redir .* 302')
        self.assertLess(foreground.index("handle @r2"), foreground.index("handle @media"))
        self.assertRegex(foreground, r'@media path /pkgs/\* /dist/\*\s+handle @media \{\s+header >?Cache-Control "no-store"')
        self.assertRegex(upstream, r'@media path /pkgs/\* /dist/\*\s+header @media >?Cache-Control "no-store"')
        for part in foreground, upstream:
            self.assertRegex(part, r'@release_files path /get /manifest\.json\s+header @release_files >?Cache-Control "no-cache"')
            self.assertIn('header /get Content-Type "text/plain; charset=utf-8"', part)

    def test_deploy_preserves_settings_and_build_runs_both_guards(self):
        deploy = (ROOT / "server/deploy-win.ps1").read_text()
        for value in ("CNDBGO_PUBLIC_MIRROR=$Mirror", "CNDBGO_CDN=$CdnValue",
                      "ContainsKey('CdnBaseUrl')", "ContainsKey('PublicMirror')", "$Previous['CNDBGO_PUBLIC_MIRROR']",
                      "$Previous['CNDBGO_CDN']", "local default_mirror='(https://", "if ($DisableCdn)"):
            self.assertIn(value, deploy)
        build = (ROOT / "scripts/package-release.sh").read_text()
        guards = (
            "go test ./internal/core -run 'TestDefaultDownloaderTransport|TestParallel|"
            "TestDefault24Ranges|TestDownloadWorkerBounds|TestSequentialFallback'",
            "PYTHONDONTWRITEBYTECODE=1 python3 -B -m unittest tests/test_download_guard.py",
        )
        for guard in guards:
            self.assertLess(build.index("\n" + guard), build.index(" go build "))
        self.assertIn("trap cleanup EXIT", build)


class R2Tests(unittest.TestCase):
    def test_audit_requires_credentials_when_environment_is_missing_or_empty(self):
        for env in ({}, {"CNDBGO_R2_CREDENTIALS": ""}):
            with self.subTest(env=env), patch.dict(os.environ, env, clear=True), \
                    contextlib.redirect_stderr(io.StringIO()) as output:
                self.assertEqual(publish.main(["--audit"]), 1)
                self.assertIn("Specify --credentials or set CNDBGO_R2_CREDENTIALS", output.getvalue())

    def test_credentials_environment_default_and_command_line_override(self):
        env = {"CNDBGO_R2_CREDENTIALS": "environment.json"}
        with patch.dict(os.environ, env), patch.object(publish, "credentials", return_value=()), \
                patch.object(publish, "R2"), patch.object(publish, "audit"):
            self.assertEqual(publish.main(["--audit"]), 0)
            publish.credentials.assert_called_once_with(Path("environment.json"))
            publish.credentials.reset_mock()
            self.assertEqual(publish.main(["--audit", "--credentials", "explicit.json"]), 0)
            publish.credentials.assert_called_once_with(Path("explicit.json"))

    def test_sigv4_signs_canonical_request(self):
        stamp = datetime(2026, 12, 17, 12, 30, 59, tzinfo=timezone.utc)
        payload_hash = hashlib.sha256(b"").hexdigest()
        headers = publish.sigv4("PUT", "https://r2.invalid/fixture/pkgs/a%20b?partNumber=1&uploadId=x%2Fy",
                                {"Cache-Control": "  no-store ", "Content-Type": "application/octet-stream"},
                                payload_hash, "fixture-key", "fixture-secret", stamp)
        names = "cache-control;content-type;host;x-amz-content-sha256;x-amz-date"
        canonical = (
            "PUT\n/fixture/pkgs/a%20b\npartNumber=1&uploadId=x%2Fy\n"
            "cache-control:no-store\ncontent-type:application/octet-stream\nhost:r2.invalid\n"
            f"x-amz-content-sha256:{payload_hash}\nx-amz-date:20261217T123059Z\n\n{names}\n{payload_hash}"
        )
        scope = "20261217/auto/s3/aws4_request"
        message = f"AWS4-HMAC-SHA256\n20261217T123059Z\n{scope}\n" + hashlib.sha256(canonical.encode()).hexdigest()
        secret = b"AWS4fixture-secret"
        for step in [*scope.split("/"), message]:
            secret = hmac.new(secret, step.encode(), hashlib.sha256).digest()
        self.assertEqual(headers["Authorization"], f"AWS4-HMAC-SHA256 Credential=fixture-key/{scope}, "
                                                  f"SignedHeaders={names}, Signature={secret.hex()}")

    def test_audit_enforce_and_tls_eof_recovery(self):
        expected = sorted(publish.catalog_paths())
        stale = "pkgs/extra media.iso"
        objects = {key: "private, NO-STORE" for key in expected}
        objects[stale] = "x-no-store"
        objects["other.bin"] = ""
        copy_requests = []
        pages = []
        probes = []

        class R2Handler(Handler):
            def object_key(self):
                return unquote(urlsplit(self.path).path.removeprefix("/fixture/"))

            def do_GET(self):
                query = parse_qs(urlsplit(self.path).query)
                if "list-type" not in query:
                    key = unquote(self.path.lstrip("/"))
                    probes.append((key, self.headers["Range"], self.headers["User-Agent"], self.headers["Accept-Encoding"]))
                    self.send(206, b"x" * 64, **{"Content-Range": "bytes 0-63/512", "Cache-Control": objects[key]})
                    return
                pages.append(query)
                second = "continuation-token" in query
                keys = sorted(objects)
                items = "".join(f"<Contents><Key>{escape(quote(key, safe='/'))}</Key></Contents>"
                                for key in (keys[7:] if second else keys[:7]))
                controls = "<IsTruncated>false</IsTruncated>" if second else (
                    "<IsTruncated>true</IsTruncated><NextContinuationToken>a+/=</NextContinuationToken>")
                body = ('<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">'
                        f"<EncodingType>url</EncodingType>{controls}{items}</ListBucketResult>")
                self.send(200, body.encode())

            def do_HEAD(self):
                self.send(200, **{"Cache-Control": objects[self.object_key()], "Content-Type": "application/x-fixture",
                                  "X-Amz-Meta-Owner": "fixture", "ETag": '"fixture-etag"'})

            def do_PUT(self):
                key = self.object_key()
                copy_requests.append((key, self.headers))
                objects[key] = self.headers["Cache-Control"]
                self.send(200, b"<CopyObjectResult><ETag>fixture</ETag></CopyObjectResult>")

        with tempfile.TemporaryDirectory() as directory, loopback(R2Handler) as endpoint:
            credential_file = Path(directory) / "r2.json"
            credential_file.write_text(json.dumps({"endpoint": endpoint, "bucket": "fixture",
                                                  "access_key_id": "fixture-key", "secret_access_key": "fixture-secret"}))
            args = ["--credentials", str(credential_file), "--public-base", endpoint, "--no-proxy"]
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(publish.main([*args, "--audit"]), 1)
            self.assertIn(f"Cache-Control is missing no-store: {stale!r}", stderr.getvalue())
            objects.pop(expected[0])
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(publish.main([*args, "--audit"]), 1)
            self.assertIn(f"missing in R2: {expected[0]!r}", stderr.getvalue())
            objects[expected[0]] = "no-store"
            client = publish.R2(*publish.credentials(credential_file), no_proxy=True)
            real_open = client.opener.open

            def interrupt_once(*args, **kwargs):
                if opener.call_count == 1:
                    raise ssl.SSLEOFError("fixture TLS EOF")
                return real_open(*args, **kwargs)

            with patch.object(client.opener, "open", side_effect=interrupt_once) as opener, \
                    patch.object(publish.time, "sleep") as sleep:
                self.assertEqual(set(client.keys()), set(objects))
                sleep.assert_called_once_with(1)
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(publish.main([*args, "--enforce-no-store", "--audit"]), 0)
        self.assertIn({"list-type": ["2"], "encoding-type": ["url"], "continuation-token": ["a+/="]}, pages)
        self.assertCountEqual([key for key, _ in copy_requests], [stale, "other.bin"])
        self.assertCountEqual(probes, [(key, "bytes=0-63", "cndbgo/0.2.0", "identity") for key in (stale, "other.bin")])
        for key, headers in copy_requests:
            self.assertEqual(headers["x-amz-copy-source"], "/fixture/" + quote(key, safe="/"))
            self.assertEqual(headers["x-amz-metadata-directive"], "REPLACE")
            self.assertEqual(headers["Cache-Control"], "no-store")
            self.assertEqual(headers["Content-Type"], "application/x-fixture")
            self.assertEqual(headers["x-amz-meta-owner"], "fixture")
            self.assertEqual(headers["x-amz-copy-source-if-match"], '"fixture-etag"')

    def test_streaming_upload_rewinds_after_retry_and_rejects_bad_dist(self):
        uploads = []

        class R2Handler(Handler):
            def do_PUT(self):
                uploads.append((self.path, self.headers, self.rfile.read(int(self.headers["Content-Length"]))))
                self.send(503 if len(uploads) == 1 else 200)

        with tempfile.TemporaryDirectory() as directory, loopback(R2Handler) as endpoint:
            www = Path(directory)
            (www / "dist").mkdir()
            for key in publish.DIST_KEYS:
                binary = www / key
                binary.write_bytes(key.encode() * 256)
                digest = hashlib.sha256(binary.read_bytes()).hexdigest()
                binary.with_name(binary.name + ".sha256").write_text(f"{digest}  {binary.name}\n")
            client = publish.R2(endpoint, "fixture", "fixture-key", "fixture-secret", no_proxy=True)
            options = type("Options", (), {"sync_dist": True, "www": www, "upload": None})
            bad_sidecar = www / (publish.DIST_KEYS[-1] + ".sha256")
            checksum = bad_sidecar.read_text()
            bad_sidecar.write_text(f"{'0'*64}  {bad_sidecar.stem}\n")
            with self.assertRaisesRegex(publish.Failure, "SHA256 mismatch"):
                publish.upload_files(client, options)
            self.assertEqual(uploads, [])
            bad_sidecar.write_text(checksum)
            with patch.object(publish.time, "sleep") as sleep, contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(publish.upload_files(client, options), list(publish.DIST_KEYS))
                sleep.assert_called_once_with(1)
        self.assertEqual(len(uploads), 3)
        self.assertEqual(uploads[0][2], uploads[1][2])
        for path, headers, payload in uploads:
            self.assertIn(path.removeprefix("/fixture/"), publish.DIST_KEYS)
            self.assertEqual(headers["Cache-Control"], "no-store")
            self.assertEqual(headers["Content-Type"], "application/octet-stream")
            self.assertEqual(headers["x-amz-content-sha256"], hashlib.sha256(payload).hexdigest())

    def test_large_upload_signs_parts_and_sets_no_store_on_the_object(self):
        client = publish.R2("https://fixture.invalid", "fixture", "fixture-key", "fixture-secret", no_proxy=True)
        data = bytes(range(130))
        parts = []

        def request(method, key, *, query, headers, body, digest=publish.EMPTY_SHA256, result=None):
            self.assertEqual(key, "pkgs/large.iso")
            if query == {"uploads": ""}:
                self.assertEqual((method, headers["Cache-Control"]), ("POST", "no-store"))
                return ET.fromstring("<InitiateMultipartUploadResult><UploadId>id</UploadId></InitiateMultipartUploadResult>")
            if method == "PUT":
                body.seek(0)
                chunk = body.read(256)
                parts.append(chunk)
                self.assertEqual(query, {"uploadId": "id", "partNumber": str(len(parts))})
                self.assertEqual((headers["Content-Length"], digest), (len(chunk), hashlib.sha256(chunk).hexdigest()))
                return {"ETag": f'"part{len(parts)}"'}
            self.assertEqual((method, query, result), ("POST", {"uploadId": "id"}, "CompleteMultipartUploadResult"))
            self.assertEqual([tag.text for tag in ET.fromstring(body).findall("Part/ETag")],
                             ['"part1"', '"part2"', '"part3"'])

        with patch.object(publish, "SINGLE_REQUEST_LIMIT", 64), patch.object(publish, "MIB", 1), \
                patch.object(client, "request", side_effect=request):
            client.upload("pkgs/large.iso", io.BytesIO(data), len(data), hashlib.sha256(data).hexdigest())
        self.assertEqual(parts, [data[:64], data[64:128], data[128:]])

    def test_upload_and_public_probe_honor_proxy_settings(self):
        requests = []
        key = "pkgs/fixture.bin"

        class ProxyFixture(Handler):
            def do_PUT(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                requests.append(("PUT", self.path))
                self.send(200)

            def do_GET(self):
                requests.append(("GET", self.path))
                self.send(206, b"x" * 64, **{"Content-Range": "bytes 0-63/128", "Cache-Control": "no-store"})

        with tempfile.TemporaryDirectory() as directory, loopback(ProxyFixture) as endpoint, \
                loopback(ProxyFixture) as proxy, contextlib.redirect_stdout(io.StringIO()):
            credentials = Path(directory) / "credentials.json"
            credentials.write_text(json.dumps({"endpoint": endpoint, "bucket": "fixture",
                                               "access_key_id": "fixture-key", "secret_access_key": "fixture-secret"}))
            payload = Path(directory) / "media.bin"
            payload.write_bytes(b"x" * 128)
            args = ["--credentials", str(credentials), "--public-base", endpoint, "--upload", f"{key}={payload}"]
            proxies = {"HTTP_PROXY": proxy, "http_proxy": proxy, "NO_PROXY": "unused.invalid", "no_proxy": "unused.invalid"}
            with patch.dict(os.environ, proxies):
                self.assertEqual(publish.main(args), 0)
                self.assertEqual(publish.main([*args, "--no-proxy"]), 0)
                with patch.dict(os.environ, {"NO_PROXY": "127.0.0.1", "no_proxy": "127.0.0.1"}):
                    self.assertEqual(publish.main(args), 0)

        direct = [("PUT", f"/fixture/{key}"), ("GET", f"/{key}")]
        self.assertEqual(requests, [(method, endpoint + path) for method, path in direct] + direct * 2)


class SpeedTests(unittest.TestCase):
    @contextlib.contextmanager
    def fixture(self, fault="", *, block_chunks=False):
        observations = []
        fault_hits = 0
        active = 0
        ready = threading.Event()
        lock = threading.Lock()
        extra = "pkgs/dm8/extra.iso"
        r2_paths = speed.STANDALONE_OBJECTS
        total = 2 * speed.MIB + 73

        class CDN(Handler):
            def do_GET(self):
                nonlocal active, fault_hits
                start, end = map(int, self.headers["Range"].removeprefix("bytes=").split("-"))
                observations.append((self.path, self.headers["Range"], self.headers["User-Agent"],
                                     self.headers["Accept-Encoding"], self.request_version))
                if fault == "status" and self.path == "/" + r2_paths[0]:
                    self.send(200, b"x" * 64)
                    return
                if fault in ("transient", "persistent") and self.path == "/" + r2_paths[0]:
                    fault_hits += 1
                    if fault_hits == 1 or fault == "persistent":
                        self.send(503)
                        return
                headers = {"Content-Range": f"bytes {start}-{end}/{total}", "Cache-Control": "private, no-store"}
                if fault == "cache" and self.path == "/" + r2_paths[0]:
                    headers["Cache-Control"] = "x-no-store"
                if end > 63 and block_chunks:
                    with lock:
                        active += 1
                        if active == 3:
                            ready.set()
                    if not ready.wait(3):
                        self.send(503)
                        return
                if end > 63 and fault == "slow":
                    time.sleep(0.025)
                if start == 0 and end > 63 and fault == "truncated":
                    fault_hits += 1
                    if fault_hits == 1:
                        self.send(206, b"x" * 32, **headers, **{"Content-Length": str(end + 1), "Connection": "close"})
                        return
                self.send(206, b"x" * (end - start + 1), **headers)

        class Origin(Handler):
            def do_GET(self):
                path = self.path.lstrip("/")
                if path == "get":
                    self.send(200, b"#!/bin/sh", **{"Cache-Control": "no-cache"})
                elif path == "manifest.json":
                    body = json.dumps({"packages": [{"path": extra, "size": total},
                                                    {"path": "pkgs/unpublished.iso", "size": None}]}).encode()
                    self.send(200, body, **{"Cache-Control": "no-cache"})
                elif path == extra:
                    CDN.do_GET(self)
                elif path in r2_paths:
                    if self.headers.get("Range") != "bytes=0-63":
                        self.send(400)
                    else:
                        self.send(302, Location=cdn + self.path)
                else:
                    self.send(404)

        with loopback(CDN) as cdn, loopback(Origin) as origin:
            yield origin, cdn, observations

    def run_gate(self, origin, cdn, *extra):
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            code = speed.main(["--mirror", origin, "--expected-cdn", cdn, "--json", *extra])
        return code, json.loads(output.getvalue())

    def test_redirect_ranges_and_parallel_throughput(self):
        with self.fixture(block_chunks=True) as (origin, cdn, observed):
            code, result = self.run_gate(origin, cdn, "--all-published", "--chunk-mib", "1", "--workers", "3")
        self.assertEqual(code, 0, result)
        self.assertEqual(len(result["objects"]), 13)
        self.assertEqual(result["benchmark"]["bytes"], 2 * speed.MIB + 73)
        self.assertEqual(result["benchmark"]["chunks"], 3)
        self.assertGreaterEqual(result["benchmark"]["mib_per_sec"], 1.0)
        self.assertCountEqual([item[1] for item in observed if item[1] != "bytes=0-63"],
                              ["bytes=0-1048575", "bytes=1048576-2097151", "bytes=2097152-2097224"])
        self.assertTrue(all(item[2:] == ("cndbgo/0.2.0", "identity", "HTTP/1.1") for item in observed))

    def test_default_speed_gate_reports_measured_throughput_after_previous_deadline(self):
        with self.fixture() as (origin, cdn, _), patch.object(speed, "time") as clock:
            clock.monotonic.side_effect = itertools.chain([100.0], itertools.repeat(101.6))
            result = speed.verify(mirror=origin, expected_cdn=cdn, chunk_mib=1)
            self.assertAlmostEqual(result["benchmark"]["mib_per_sec"], 1.25, places=2)

            clock.monotonic.side_effect = itertools.chain([100.0], itertools.repeat(116.0))
            code, result = self.run_gate(origin, cdn, "--chunk-mib", "1")
        self.assertEqual(code, 1)
        self.assertIn("throughput 0.13 MiB/s is below 1 MiB/s", result["error"])

    def test_benchmark_uses_read_when_read1_is_unavailable(self):
        with self.fixture() as (origin, cdn, _), patch.object(speed.http.client.HTTPResponse, "read1", None):
            code, result = self.run_gate(origin, cdn, "--chunk-mib", "1", "--min-mib-per-sec", "0")
        self.assertEqual(code, 0, result)
        self.assertEqual(result["benchmark"]["bytes"], 2 * speed.MIB + 73)

    def test_probe_recovers_from_tls_eof_on_a_new_connection(self):
        connect = speed.http.client.HTTPConnection.connect
        connections = []
        with self.fixture() as (origin, cdn, observed):
            cdn_port = urlsplit(cdn).port

            def fail_first_cdn_connection(connection):
                if connection.port == cdn_port:
                    connections.append(connection)
                    if len(connections) == 1:
                        raise ssl.SSLEOFError("fixture TLS handshake EOF")
                return connect(connection)

            with patch.object(speed.http.client.HTTPConnection, "connect", fail_first_cdn_connection), \
                    patch.object(speed.time, "sleep") as sleep:
                code, result = self.run_gate(origin, cdn, "--skip-benchmark")
        self.assertEqual(code, 0, result)
        self.assertEqual(len(observed), len(speed.STANDALONE_OBJECTS))
        self.assertEqual(len(connections), len(observed) + 1)
        self.assertIsNot(connections[0], connections[1])
        sleep.assert_called_once_with(0.5)

    def test_probe_retries_http_503_up_to_five_attempts(self):
        for fault, attempts, delays in (("transient", 2, [0.5]), ("persistent", 5, [0.5, 1, 1.5, 2])):
            with self.subTest(fault=fault), self.fixture(fault) as (origin, cdn, observed), \
                    patch.object(speed.time, "sleep") as sleep:
                code, result = self.run_gate(origin, cdn, "--skip-benchmark")
                requests = [item for item in observed if item[0] == "/" + speed.STANDALONE_OBJECTS[0]]
                self.assertEqual(len(requests), attempts)
                self.assertEqual([call.args[0] for call in sleep.call_args_list], delays)
                if fault == "persistent":
                    self.assertEqual(code, 1)
                    self.assertIn("after 5 attempts (HTTP 503)", result["error"])
                else:
                    self.assertEqual(code, 0, result)

    def test_benchmark_retries_a_truncated_body_without_double_counting(self):
        with self.fixture("truncated") as (origin, cdn, observed), patch.object(speed.time, "sleep") as sleep:
            code, result = self.run_gate(origin, cdn, "--chunk-mib", "1", "--min-mib-per-sec", "0")
        self.assertEqual(code, 0, result)
        self.assertEqual(result["benchmark"]["bytes"], 2 * speed.MIB + 73)
        self.assertCountEqual([item[1] for item in observed if item[1] != "bytes=0-63"],
                              ["bytes=0-1048575", "bytes=0-1048575", "bytes=1048576-2097151", "bytes=2097152-2097224"])
        sleep.assert_called_once_with(0.5)

    def test_rejects_ignored_range_missing_no_store_and_slow_download(self):
        for fault, expected in (("status", "expected HTTP 206, got HTTP 200"),
                                ("cache", "Cache-Control is missing no-store"), ("slow", "is below")):
            with self.subTest(fault=fault), self.fixture(fault) as (origin, cdn, observed):
                code, result = self.run_gate(origin, cdn, "--chunk-mib", "1", "--workers", "3",
                                             "--min-mib-per-sec", "10000")
                self.assertEqual(code, 1)
                self.assertIn(expected, result["error"])
                if fault == "slow":
                    self.assertEqual(sum(item[1] != "bytes=0-63" for item in observed), 3)
                else:
                    self.assertEqual(len(observed), 1)

    def test_cloud_gate_stops_before_cloud_access(self):
        with tempfile.TemporaryDirectory() as directory, self.fixture("status") as (origin, _, _):
            args = cloud.arguments(["--mirror", origin, "--targets", "centos7-amd64", "--min-mirror-mib-per-sec", "0"])
            run = Path(directory)
            with patch.object(cloud, "credentials") as creds, patch.object(cloud, "Alibaba") as api, \
                    contextlib.redirect_stderr(io.StringIO()), contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(cloud.execute(args, run, "fixture"), 1)
                creds.assert_not_called()
                api.assert_not_called()
            report = json.loads((run / "report.json").read_text())
            self.assertIn("expected HTTP 206, got HTTP 200", report["error"])
            self.assertEqual(report["cleanup"], {})

    def test_cloud_protocol_only_checks_all_published_and_uses_media_mirror(self):
        with self.fixture() as (origin, cdn, observed), contextlib.redirect_stdout(io.StringIO()):
            args = cloud.arguments(["--skip-media-upload", "--media-mirror", origin,
                                    "--expected-cdn", cdn, "--min-mirror-mib-per-sec", "0"])
            cloud.verify_mirror_speed_gate(args)
        self.assertEqual(len(observed), 13)
        self.assertTrue(all(item[1] == "bytes=0-63" for item in observed))
