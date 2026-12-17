#!/usr/bin/env python3
"""Audit and publish R2 release objects with Cache-Control: no-store."""

import argparse
from contextlib import ExitStack
from datetime import datetime, timezone
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import re
import ssl
import stat
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.parse import quote, unquote, urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
from xml.etree import ElementTree as ET

SERVER = Path(__file__).resolve().parent
DIST_KEYS = ("dist/cndbgo-linux-amd64", "dist/cndbgo-linux-arm64")
MIB = 1024 * 1024
SINGLE_REQUEST_LIMIT = 5 * 1024 * MIB - 5 * MIB
EMPTY_SHA256 = hashlib.sha256(b"").hexdigest()
NAMESPACES = {"s3": "*"}
TRANSIENT_CODES = {"InternalError", "ServiceUnavailable", "SlowDown", "RequestTimeout"}


class Failure(Exception):
    pass


class RetryResponse(Failure):
    pass


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


def has_no_store(headers):
    return any(item.strip().lower() == "no-store"
               for value in headers.get_all("Cache-Control", []) for item in value.split(","))


def valid_key(key):
    if (not isinstance(key, str) or not key or
            any(part in ("", ".", "..") for part in key.split("/")) or
            any(ord(character) < 32 or ord(character) == 127 for character in key)):
        raise Failure("Invalid object key")
    return key


def catalog_paths():
    data = json.loads((SERVER / "r2-objects.json").read_text(encoding="utf-8"))
    caddy = (SERVER / "Caddyfile").read_text(encoding="utf-8")
    match = re.search(r"(?m)^\s*@r2\s*\{\s*?\n(.*?)^\s*\}", caddy, re.S)
    objects = data["objects"]
    if not isinstance(objects, list) or not objects:
        raise Failure("R2 manifest must contain a non-empty objects list")
    expected = {valid_key(key) for key in objects}
    paths = re.findall(r"(?m)^\s*path[ \t]+([^\r\n]+)", match.group(1)) if match else []
    adapted = [path for line in paths for path in line.split()]
    if len(expected) != len(objects) or len(adapted) != len(expected) or set(adapted) != {"/" + key for key in expected}:
        raise Failure("r2-objects.json and Caddyfile @r2 paths differ")
    return expected


def base_url(value, *, endpoint=False):
    parsed = urlsplit(value)
    schemes = ("https", "http") if not endpoint or parsed.hostname == "127.0.0.1" else ("https",)
    if (parsed.scheme not in schemes or not parsed.hostname or parsed.username is not None
            or parsed.password is not None or parsed.query or parsed.fragment
            or (endpoint and parsed.path not in ("", "/"))
            or any(character.isspace() or ord(character) < 32 for character in value)):
        raise ValueError
    _ = parsed.port
    return value.rstrip("/")


def credentials(filename):
    if filename is None:
        raise Failure("Specify --credentials or set CNDBGO_R2_CREDENTIALS to an R2 credentials file")
    try:
        values = json.loads(filename.read_text(encoding="utf-8"))
        endpoint, bucket, access, secret = (values[field] for field in
                                             ("endpoint", "bucket", "access_key_id", "secret_access_key"))
        if not all(isinstance(value, str) and value and value.isascii() and not any(
                character.isspace() or ord(character) < 32 for character in value)
                   for value in (endpoint, bucket, access, secret)):
            raise ValueError
        if not re.fullmatch(r"[a-z0-9][a-z0-9.-]*", bucket):
            raise ValueError
        return base_url(endpoint, endpoint=True), bucket, access, secret
    except (OSError, ValueError, KeyError, TypeError):
        raise Failure("Could not read valid R2 credentials (endpoint, bucket, access_key_id, secret_access_key)") from None


def sign(key, value):
    return hmac.digest(key, value.encode("utf-8"), "sha256")


def sigv4(method, url, headers, payload_hash, access, secret, now):
    parsed = urlsplit(url)
    stamp = now.strftime("%Y%m%dT%H%M%SZ")
    day = stamp[:8]
    scope = f"{day}/auto/s3/aws4_request"
    signed = {name.lower(): " ".join(str(value).split()) for name, value in headers.items()}
    signed.update({"host": parsed.netloc, "x-amz-date": stamp, "x-amz-content-sha256": payload_hash})
    names = ";".join(sorted(signed))
    canonical_headers = "".join(f"{name}:{signed[name]}\n" for name in sorted(signed))
    canonical = "\n".join((method, parsed.path, parsed.query, canonical_headers, names, payload_hash))
    message = "\n".join(("AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()))
    signing_key = sign(sign(sign(sign(("AWS4" + secret).encode(), day), "auto"), "s3"), "aws4_request")
    signature = sign(signing_key, message).hex()
    return {**signed, "Authorization": f"AWS4-HMAC-SHA256 Credential={access}/{scope}, "
                                       f"SignedHeaders={names}, Signature={signature}"}


def request_with_retry(opener, make_request, read_response, operation):
    for attempt in range(6):
        try:
            with opener.open(make_request(), timeout=30) as response:
                return read_response(response)
        except HTTPError as error:
            code = error.code
            error.close()
            detail = f"HTTP {code}"
            if code != 429 and not 500 <= code < 600:
                raise Failure(f"{operation}: {detail}") from None
        except (ssl.SSLEOFError, URLError, TimeoutError, http.client.HTTPException, OSError, RetryResponse) as error:
            detail = type(error).__name__
        except (ValueError, UnicodeError):
            raise Failure(f"{operation}: invalid HTTP request or response") from None
        if attempt < 5:
            time.sleep(2 ** attempt)
    raise Failure(f"{operation}: {detail} after 5 retries")


def xml_result(response, tag):
    try:
        root = ET.fromstring(response.read())
    except ET.ParseError:
        raise RetryResponse("incomplete XML response") from None
    name = root.tag.rsplit("}", 1)[-1]
    if name == "Error" and root.findtext("s3:Code", namespaces=NAMESPACES) in TRANSIENT_CODES:
        raise RetryResponse("transient S3 response")
    if name != tag:
        raise Failure(f"R2 did not return a successful {tag} response")
    return root


def http_opener(no_proxy):
    proxy = ProxyHandler({}) if no_proxy else ProxyHandler()
    return build_opener(proxy, NoRedirect())


class R2:
    def __init__(self, endpoint, bucket, access, secret, *, no_proxy=False):
        self.endpoint = endpoint
        self.bucket = bucket
        self.access = access
        self.secret = secret
        self.opener = http_opener(no_proxy)

    def request(self, method, key="", *, query=None, headers=None, body=None,
                digest=EMPTY_SHA256, result=None):
        suffix = "/" + quote(key, safe="/") if key else ""
        url = f"{self.endpoint}/{quote(self.bucket, safe='')}{suffix}"
        if query:
            encoded = sorted((quote(name, safe=""), quote(value, safe="")) for name, value in query.items())
            url += "?" + "&".join(f"{name}={value}" for name, value in encoded)

        def make_request():
            if hasattr(body, "seek"):
                body.seek(0)
            signed = sigv4(method, url, headers or {}, digest, self.access, self.secret, datetime.now(timezone.utc))
            return Request(url, data=body, headers=signed, method=method)

        def read_response(response):
            return xml_result(response, result) if result else response.headers

        return request_with_retry(self.opener, make_request, read_response, method + (f" {key!r}" if key else " bucket"))

    def keys(self):
        query = {"list-type": "2", "encoding-type": "url"}
        tokens = set()
        while True:
            root = self.request("GET", query=query, result="ListBucketResult")
            encoded = root.findtext("s3:EncodingType", namespaces=NAMESPACES) == "url"
            for item in root.findall("s3:Contents/s3:Key", NAMESPACES):
                if item.text:
                    yield unquote(item.text, errors="strict") if encoded else item.text
            if root.findtext("s3:IsTruncated", namespaces=NAMESPACES) != "true":
                return
            token = root.findtext("s3:NextContinuationToken", namespaces=NAMESPACES)
            if not token or token in tokens:
                raise Failure("Invalid R2 bucket continuation token")
            tokens.add(token)
            query["continuation-token"] = token

    def multipart(self, key, size, metadata, upload_part):
        query = {"uploads": ""}
        root = self.request("POST", key, query=query, headers=metadata, body=b"", result="InitiateMultipartUploadResult")
        upload_id = root.findtext("s3:UploadId", namespaces=NAMESPACES)
        if not upload_id:
            raise Failure("R2 multipart upload is missing an UploadId")
        query = {"uploadId": upload_id}
        parts = ET.Element("CompleteMultipartUpload")
        part_size = max(64 * MIB, (size + 9999) // 10000)
        try:
            for number, offset in enumerate(range(0, size, part_size), 1):
                length = min(part_size, size - offset)
                etag = upload_part(offset, length, {**query, "partNumber": str(number)})
                if not etag:
                    raise Failure("R2 multipart upload is missing a part ETag")
                part = ET.SubElement(parts, "Part")
                ET.SubElement(part, "PartNumber").text = str(number)
                ET.SubElement(part, "ETag").text = etag
            body = ET.tostring(parts, encoding="utf-8")
            self.request("POST", key, query=query, headers={"Content-Type": "application/xml"}, body=body,
                         digest=hashlib.sha256(body).hexdigest(), result="CompleteMultipartUploadResult")
        except (Failure, OSError, KeyboardInterrupt):
            try:
                self.request("DELETE", key, query=query)
            except Failure:
                print(f"Could not abort multipart upload for {key!r}", file=sys.stderr)
            raise

    def copy_metadata(self, key, original):
        metadata = {name: value for name, value in original.items()
                    if name.lower().startswith("x-amz-meta-") or name.lower() in
                    ("content-disposition", "content-encoding", "content-language", "expires", "x-amz-storage-class")}
        metadata.update({"Cache-Control": "no-store", "Content-Type": original.get("Content-Type")
                         or "application/octet-stream"})
        source = {"x-amz-copy-source": f"/{quote(self.bucket, safe='')}/{quote(key, safe='/')}"}
        if original.get("ETag"):
            source["x-amz-copy-source-if-match"] = original["ETag"]
        size = int(original.get("Content-Length", "0"))
        if size <= SINGLE_REQUEST_LIMIT:
            self.request("PUT", key, headers={**metadata, **source, "x-amz-metadata-directive": "REPLACE"},
                         body=b"", result="CopyObjectResult")
            return

        def copy_part(offset, length, query):
            headers = {**source, "x-amz-copy-source-range": f"bytes={offset}-{offset + length - 1}"}
            part = self.request("PUT", key, query=query, headers=headers, body=b"", result="CopyPartResult")
            return part.findtext("s3:ETag", namespaces=NAMESPACES)

        self.multipart(key, size, metadata, copy_part)

    def upload(self, key, file, size, digest):
        metadata = {"Cache-Control": "no-store", "Content-Type": "application/octet-stream"}
        if size <= SINGLE_REQUEST_LIMIT:
            self.request("PUT", key, headers={**metadata, "Content-Length": size}, body=file, digest=digest)
            return

        def upload_part(offset, length, query):
            part = FileSlice(file, offset, length)
            checksum = sha256_stream(part)
            headers = self.request("PUT", key, query=query, headers={"Content-Length": length}, body=part, digest=checksum)
            return headers.get("ETag")

        self.multipart(key, size, metadata, upload_part)


class FileSlice:
    def __init__(self, file, offset, size):
        self.file, self.offset, self.size = file, offset, size
        self.seek(0)

    def seek(self, position):
        self.file.seek(self.offset + position)
        self.remaining = self.size - position

    def read(self, count):
        data = self.file.read(min(count, self.remaining))
        self.remaining -= len(data)
        return data


def sha256_stream(file):
    digest = hashlib.sha256()
    while data := file.read(MIB):
        digest.update(data)
    return digest.hexdigest()


def audit(client, expected):
    missing, unsafe = set(expected), []
    for key in client.keys():
        missing.discard(key)
        headers = client.request("HEAD", key)
        if (key in expected or key.startswith(("pkgs/", "dist/"))) and not has_no_store(headers):
            unsafe.append(key)
    issues = [f"missing in R2: {key!r}" for key in sorted(missing)]
    issues.extend(f"Cache-Control is missing no-store: {key!r}" for key in sorted(unsafe))
    if issues:
        raise Failure("\n".join(issues))
    print(f"R2 audit passed for {len(expected)} required objects and all pkgs/ and dist/ objects")


def enforce_no_store(client):
    changed = []
    for key in client.keys():
        original = client.request("HEAD", key)
        if not has_no_store(original):
            client.copy_metadata(key, original)
            changed.append(key)
            print(f"Set Cache-Control: no-store on {key!r}")
    return changed


def public_verify(public, keys, *, no_proxy=False):
    opener = http_opener(no_proxy)
    for key in keys:
        url = f"{public}/{quote(key, safe='/')}"

        def make_request():
            return Request(url, headers={"Range": "bytes=0-63", "User-Agent": "cndbgo/0.2.0",
                                         "Accept-Encoding": "identity"})

        def verify(response):
            if response.status != 206:
                raise Failure(f"{key!r}: public probe expected HTTP 206, got HTTP {response.status}")
            match = re.fullmatch(r"bytes 0-63/([0-9]+)", response.headers.get("Content-Range", ""))
            if not match or int(match[1]) < 64:
                raise Failure(f"{key!r}: public probe received an invalid Content-Range")
            if not has_no_store(response.headers):
                raise Failure(f"{key!r}: public Cache-Control is missing no-store")
            if response.headers.get("Content-Encoding", "").strip().lower() not in ("", "identity"):
                raise Failure(f"{key!r}: public probe expected identity Content-Encoding")
            if len(response.read(65)) != 64:
                raise RetryResponse("incomplete public probe response")

        request_with_retry(opener, make_request, verify, f"Public Range probe for {key!r}")
        print(f"Public HTTP 206 and no-store verified for {key!r}")


def upload_files(client, options):
    files = {}
    if options.sync_dist:
        for key in DIST_KEYS:
            files[key] = (options.www / key, True)
    for spec in options.upload or ():
        key, separator, path = spec.partition("=")
        valid_key(key)
        if key in files or (separator and not path):
            raise Failure(f"Invalid or repeated upload target {key!r}")
        if separator:
            file = Path(path)
        else:
            file = (options.www / key).resolve()
            if not file.is_relative_to(options.www.resolve()):
                raise Failure(f"Upload source is outside --www for {key!r}")
        files[key] = (file, False)
    with ExitStack() as stack:
        prepared = {}
        for key, (path, verify_sidecar) in files.items():
            file = stack.enter_context(path.open("rb"))
            info = os.fstat(file.fileno())
            if not stat.S_ISREG(info.st_mode):
                raise Failure(f"Upload source must be a regular file for {key!r}")
            digest = sha256_stream(file)
            if verify_sidecar:
                sidecar = path.with_name(path.name + ".sha256").read_text(encoding="ascii").split()
                if len(sidecar) != 2 or sidecar != [digest, path.name]:
                    raise Failure(f"SHA256 mismatch for {key!r}")
            prepared[key] = (file, info.st_size, digest)
        for key, (file, size, digest) in prepared.items():
            client.upload(key, file, size, digest)
            print(f"Uploaded {key!r} (SHA256 {digest})")
    return list(files)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--credentials", type=Path, default=os.getenv("CNDBGO_R2_CREDENTIALS") or None)
    parser.add_argument("--www", type=Path, default=SERVER / "www")
    parser.add_argument("--public-base", default="https://dl.cndbgo.cn")
    parser.add_argument("--no-proxy", action="store_true", help="Connect directly to R2 and the public CDN")
    parser.add_argument("--skip-public-verify", action="store_true")
    parser.add_argument("--audit", action="store_true")
    parser.add_argument("--enforce-no-store", action="store_true")
    parser.add_argument("--sync-dist", action="store_true")
    parser.add_argument("--upload", action="append", metavar="KEY[=LOCAL_PATH]")
    args = parser.parse_args(argv)
    if not (args.audit or args.enforce_no_store or args.sync_dist or args.upload):
        parser.error("Specify --audit, --enforce-no-store, --sync-dist or --upload")
    try:
        expected = catalog_paths()
        public = None if args.skip_public_verify else base_url(args.public_base)
        client = R2(*credentials(args.credentials), no_proxy=args.no_proxy)
        changed = enforce_no_store(client) if args.enforce_no_store else []
        if args.sync_dist or args.upload:
            changed.extend(upload_files(client, args))
        if public:
            public_verify(public, dict.fromkeys(changed), no_proxy=args.no_proxy)
        if args.audit:
            audit(client, expected)
    except Failure as error:
        print(f"R2 publication failed: {error}", file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyError, TypeError) as error:
        print(f"R2 publication failed ({type(error).__name__})", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
