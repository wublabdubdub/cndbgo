#!/usr/bin/env python3
"""Provision disposable release-test hosts and verify the static CLI over SSH and JDBC."""

import argparse
import base64
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import csv
from dataclasses import asdict, dataclass
from datetime import datetime, timedelta, timezone
from decimal import Decimal, InvalidOperation
import hashlib
import hmac
import http.client
import importlib.util
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tarfile
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, quote, unquote, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener, urlopen
import uuid

ROOT = Path(__file__).resolve().parents[1]
BASE = Path(os.getenv("CNDBGO_RELEASE_TEST_DIR", str(ROOT / ".cndbgo-release-test")))
PREFIX = "cndbgo-release-test"
RELEASE_BINARIES = ("cndbgo-linux-amd64", "cndbgo-linux-arm64")
DEFAULT_MIRROR = "https://cndbgo.cn"
DEFAULT_CDN = "https://dl.cndbgo.cn"
USER_AGENT = "cndbgo/0.2.0"
NETWORK = "172.26.0.0/16"
SUBNET = "172.26.1.0/24"
PORTS = {"dm8": 5236, "kingbase": 54321, "vastbase": 54322, "highgo": 5866}
WORK = "/opt/cndbgo-release-test"
STOP = threading.Event()
RUN_LIMIT = 50 * 60
RUN_DEADLINE = None
STOCK_ERRORS = {"OperationDenied.NoStock", "InvalidSpotQuantity", "Zone.NotOnSale",
                "NotEnoughInventory", "InsufficientStock", "InvalidResourceType.NotSupported",
                "OperationDenied.SpotNotSupported", "InsufficientInstanceCapacity",
                "Spot.NotMatched", "ResourceNotAvailable", "InvalidSpotStrategy"}
STAGES = ("bootstrap", "install", "native_sql", "jdbc", "lifecycle", "purge")


class Failure(Exception):
    pass


class APIError(Failure):
    def __init__(self, operation, status, code):
        self.status = status
        self.code = code if re.fullmatch(r"[\w.-]{1,96}", str(code), flags=re.ASCII) else "unknown"
        super().__init__(f"{operation}: HTTP {status} ({self.code})")


def utc():
    return datetime.now(timezone.utc)


def check_running():
    if STOP.is_set():
        raise Failure("Run interrupted")
    if RUN_DEADLINE is not None and time.monotonic() >= RUN_DEADLINE:
        raise Failure("Cloud run time limit reached")


def enc(value):
    return quote(str(value), safe="-_.~")


def query_string(params):
    return "&".join(f"{enc(key)}={enc(value)}" for key, value in sorted(params.items()))


def aliyun_sign(params, secret):
    canonical = "POST&%2F&" + enc(query_string(params))
    digest = hmac.new((secret + "&").encode(), canonical.encode(), hashlib.sha1).digest()
    return base64.b64encode(digest).decode("ascii")


def huawei_sign(method, host, path, query, data, key, secret, stamp, project=None):
    headers = {"host": host, "x-sdk-date": stamp, "content-type": "application/json"}
    if project:
        headers["x-project-id"] = project
    names = sorted(headers)
    signed = ";".join(names)
    uri = "/".join(enc(part) for part in unquote(path).split("/"))
    if not uri.endswith("/"):
        uri += "/"
    canonical = "\n".join((method, uri, query, "".join(f"{k}:{headers[k]}\n" for k in names),
                           signed, hashlib.sha256(data).hexdigest()))
    algorithm = "SDK-HMAC-SHA256"
    to_sign = "\n".join((algorithm, stamp, hashlib.sha256(canonical.encode()).hexdigest()))
    digest = hmac.new(secret.encode(), to_sign.encode(), hashlib.sha256).hexdigest()
    headers["Authorization"] = f"{algorithm} Access={key}, SignedHeaders={signed}, Signature={digest}"
    return headers


def credentials(path):
    aliases = ({"accesskeyid", "accesskey", "ak", "akid"},
               {"accesskeysecret", "secretaccesskey", "secretkey", "sk", "secret"})
    try:
        with path.open(encoding="utf-8-sig", newline="") as stream:
            rows = csv.DictReader(stream)
            if not rows.fieldnames:
                raise ValueError
            normalized = {re.sub("[^a-z0-9]", "", name.lower()): name for name in rows.fieldnames}
            columns = [next((value for name, value in normalized.items() if name in group), None)
                       for group in aliases]
            records = [tuple((row.get(column) or "").strip() for column in columns) for row in rows]
    except (OSError, UnicodeError, csv.Error, ValueError):
        raise Failure(f"Cannot read credential CSV {path.name}") from None
    populated = [record for record in records if all(record)]
    if len(populated) != 1:
        raise Failure(f"{path.name} must contain exactly one Access Key ID and Secret Access Key pair")
    return populated[0]


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


API_OPENER = build_opener(NoRedirect())


def api_request(make_request, operation, retry):
    attempts = 5 if retry else 1
    for attempt in range(attempts):
        try:
            with API_OPENER.open(make_request(), timeout=15) as response:
                body = response.read()
                item = json.loads(body) if body else {}
                if not isinstance(item, dict):
                    raise ValueError
                code = item.get("error_code") or item.get("Code")
                if code and code not in ("200", "Success", 200):
                    raise APIError(operation, response.status, code)
                return item
        except HTTPError as error:
            with error:
                try:
                    payload = json.loads(error.read(65536))
                    code = payload.get("Code") or payload.get("error_code")
                except (ValueError, AttributeError):
                    code = None
            failure = APIError(operation, error.code, code or "unknown")
        except APIError as error:
            failure = error
        except (URLError, OSError, http.client.HTTPException, ValueError):
            failure = APIError(operation, 0, "transport-or-response")
        transient = (failure.status in (0, 408, 429, 500, 502, 503, 504)
                     or failure.code.startswith(("Throttling", "ServiceUnavailable")))
        if not transient or attempt + 1 == attempts:
            raise failure from None
        time.sleep(min(2 ** attempt, 8))


def nested(item, dotted):
    for part in dotted.split("."):
        item = item.get(part, {})
    return item or []


def money(value, currency="CNY"):
    if currency not in ("CNY", "RMB", None, ""):
        raise Failure("Cloud quote is not denominated in CNY")
    try:
        amount = Decimal(str(value))
        if not amount.is_finite() or amount < 0:
            raise ValueError
        return amount
    except (InvalidOperation, ValueError):
        raise Failure("Cloud quote is missing a valid amount") from None


@dataclass(frozen=True)
class Target:
    name: str
    provider: str
    os: str
    version: str
    arch: str
    cpu: int = 4
    gib: int = 8

    @property
    def seed(self):
        return self.name == "aliyun-seed-jdbc"


TARGETS = (
    Target("kylin10-amd64", "huawei", "kylin", "10", "amd64"),
    Target("kylin10-arm64", "huawei", "kylin", "10", "arm64"),
    *(Target(f"{osid}{version.split('.')[0]}-{arch}", "aliyun", osid, version, arch)
      for osid, version in (("openeuler", "22.03"), ("openeuler", "24.03"), ("rocky", "9"),
                            ("ubuntu", "22.04"))
      for arch in ("amd64", "arm64")),
    Target("centos7-amd64", "aliyun", "centos", "7.9", "amd64"),
)
SEED = Target("aliyun-seed-jdbc", "aliyun", "ubuntu", "22.04", "amd64", 2, 4)


@dataclass
class Plan:
    target: Target
    region: str
    zone: str
    image: str
    flavor: str
    disk: str
    hourly: Decimal
    on_demand: Decimal
    spot: bool

    def json(self):
        values = asdict(self)
        for name in ("hourly", "on_demand"):
            values[name] = str(values[name])
        values["system_disk_gib"] = 40
        return values


@dataclass
class Machine:
    plan: Plan
    id: str
    private: str
    public: str


def choose_image(images, target, id_field, name_fields, timestamp):
    os_pattern = {"kylin": r"kylin|麒麟", "rocky": r"rocky", "ubuntu": r"ubuntu",
                  "openeuler": r"open[ _-]?euler", "centos": r"centos"}[target.os]
    release = r"(?<!\d)" + re.escape(target.version).replace(r"\.", r"[._-]") + r"(?!\d)"
    found = []
    for image in images:
        name = " ".join(str(image.get(field, "")) for field in name_fields).lower()
        if (re.search(os_pattern, name) and re.search(release, name)
                and not re.search(r"\b(?:desktop|gui|windows|gpu|preview|beta)\b", name)
                and image.get(id_field) and int(image.get("min_disk") or image.get("Size") or 0) <= 40):
            found.append(image)
    if found:
        return max(found, key=lambda image: (image.get(timestamp) or "", image[id_field]))
    return None


def choose_kylin_image(images, arch):
    candidates = []
    v10 = r"(?<![a-z0-9])v[ _-]*10(?!\d)"
    for image in images:
        name = (image.get("name") or "").lower()
        description = f"{name} {image.get('__os_version') or ''}".lower()
        arm = (str(image.get("__support_arm", "")).lower() == "true"
               or any(marker in name for marker in ("arm", "kunpeng", "aarch64")))
        if arm != (arch == "arm64") or not re.search(v10, description):
            continue
        if (any(marker in description for marker in ("atrust", "vaf", "安全网关", "数据网关", "软件服务器", "desktop"))
                or re.search(r"\b(?:gui|windows|gpu|preview|beta)\b", description)):
            continue
        if not image.get("id") or int(image.get("min_disk") or 0) > 40:
            continue
        sp3 = bool(re.search(v10 + r"[ _-]*sp[ _-]*3(?!\d)", description))
        candidates.append((sp3, image.get("updated_at") or "", image["id"]))
    return max(candidates)[2] if candidates else None


def cloud_init(public_key):
    return "#cloud-config\n" + json.dumps({
        "disable_root": False, "ssh_pwauth": False,
        "runcmd": [
            ["sh", "-c", "install -d -m 0700 /root/.ssh && "
             + "printf '%s\\n' " + shlex.quote(public_key) + " >> /root/.ssh/authorized_keys && "
             + "chmod 0600 /root/.ssh/authorized_keys && "
             + "(command -v restorecon >/dev/null && restorecon -R /root/.ssh || true)"],
        ],
    })


def is_owned(row, prefix, name="name"):
    label = row.get(name) or ""
    if label == prefix or label.startswith(prefix + "-"):
        return True
    tags = row.get("tags") or nested(row, "Tags.Tag")
    if isinstance(tags, dict):
        tags = [{"key": key, "value": value} for key, value in tags.items()]
    for tag in tags:
        if isinstance(tag, str):
            if tag == prefix:
                return True
            key, _, value = tag.replace(".", "=", 1).partition("=")
        else:
            key, value = tag.get("key", tag.get("TagKey")), tag.get("value", tag.get("TagValue"))
        if key == PREFIX and (prefix == PREFIX or value == prefix):
            return True
    return False


class Alibaba:
    name = "aliyun"

    def __init__(self, region, keys):
        self.region = region
        self.key, self.secret = keys

    def rpc(self, action, service="ecs", retry=True, **params):
        endpoint = f"{service}.{self.region}.aliyuncs.com"

        def request():
            values = dict(params, Action=action, RegionId=self.region, Format="JSON",
                          Version="2014-05-26" if service == "ecs" else "2016-04-28",
                          AccessKeyId=self.key, SignatureMethod="HMAC-SHA1", SignatureVersion="1.0",
                          SignatureNonce=uuid.uuid4().hex, Timestamp=utc().strftime("%Y-%m-%dT%H:%M:%SZ"))
            values["Signature"] = aliyun_sign(values, self.secret)
            return Request("https://" + endpoint + "/", query_string(values).encode(),
                           {"Content-Type": "application/x-www-form-urlencoded"}, method="POST")

        return api_request(request, f"Alibaba {action}", retry)

    def pages(self, action, path, service="ecs", **params):
        size = 50
        page = 1
        token = None
        seen = set()
        while True:
            paging = {"NextToken": token, "MaxResults": size} if token else {"PageNumber": page, "PageSize": size}
            response = self.rpc(action, service, **params, **paging)
            rows = nested(response, path)
            yield from rows
            token = response.get("NextToken")
            if token:
                if token in seen:
                    raise Failure(f"Alibaba {action} repeated its page token")
                seen.add(token)
                continue
            if seen or not rows or page * size >= int(response.get("TotalCount", page * size)):
                return
            page += 1

    def stock(self, flavor, spot):
        data = self.rpc("DescribeAvailableResource", DestinationResource="InstanceType", ResourceType="instance",
                        InstanceChargeType="PostPaid", InstanceType=flavor, IoOptimized="optimized",
                        SpotStrategy="SpotAsPriceGo" if spot else "NoSpot")
        return {zone["ZoneId"] for zone in nested(data, "AvailableZones.AvailableZone")
                for resource in nested(zone, "AvailableResources.AvailableResource")
                for available in nested(resource, "SupportedResources.SupportedResource")
                if available.get("Value") == flavor and available.get("Status") == "Available"}

    def plans(self, targets):
        families = {
            "amd64": ("ecs.e-c1m2.xlarge", "ecs.c8i.xlarge", "ecs.c7.xlarge", "ecs.c6.xlarge"),
            "arm64": ("ecs.c8y.xlarge",),
            "seed": ("ecs.e-c1m2.large", "ecs.c8i.large", "ecs.c7.large", "ecs.c6.large"),
        }
        required = {("seed" if target.seed else target.arch) for target in targets}
        candidates = {kind: {} for kind in required}
        for kind in sorted(required):
            for flavor in families[kind]:
                try:
                    normal = self.stock(flavor, False)
                except APIError as error:
                    if error.code not in STOCK_ERRORS | {"InvalidInstanceType.NotFound", "InvalidInstanceType.ValueNotSupported"}:
                        raise
                    continue
                try:
                    spot = self.stock(flavor, True)
                except APIError as error:
                    if error.code not in STOCK_ERRORS:
                        raise
                    spot = set()
                for zone in sorted(normal | spot):
                    options = candidates[kind].setdefault(zone, [])
                    options.append((zone in spot, flavor))
        zones = set.intersection(*(set(by_zone) for by_zone in candidates.values()))
        if not zones:
            raise Failure("Alibaba has no AZ with stock for every selected architecture and the seed")
        def options(zone):
            return {kind: max(by_zone[zone], key=lambda item: (item[0], -families[kind].index(item[1])))
                    for kind, by_zone in candidates.items()}
        zone = max(sorted(zones), key=lambda az: sum(spot for spot, _ in options(az).values()))
        choices = options(zone)

        images = {}
        result = []
        for target in targets:
            architecture = "x86_64" if target.arch == "amd64" else "arm64"
            if architecture not in images:
                images[architecture] = list(self.pages("DescribeImages", "Images.Image", ImageOwnerAlias="system",
                                                        Architecture=architecture, Status="Available"))
            image = choose_image(images[architecture], target, "ImageId", ("ImageId", "ImageName", "OSNameEn"),
                                 "CreationTime")
            if image is None and target.os == "openeuler":
                community = self.pages("DescribeImages", "Images.Image", ImageOwnerAlias="others", IsPublic="true",
                                       Architecture=architecture, Status="Available", ImageName="*openEuler*")
                image = choose_image(community, target, "ImageId", ("ImageId", "ImageName", "OSNameEn"), "CreationTime")
            if image is None:
                raise Failure(f"Alibaba has no matching public image for {target.name}")
            spot, flavor = choices["seed" if target.seed else target.arch]
            disk = "cloud_essd_entry" if flavor.startswith("ecs.e-") else "cloud_essd"
            on_demand = self.rate(zone, flavor, image["ImageId"], disk, False)
            hourly = self.rate(zone, flavor, image["ImageId"], disk, True) if spot else on_demand
            result.append(Plan(target, self.region, zone, image["ImageId"], flavor, disk, hourly, on_demand, spot))
        return result

    def rate(self, zone, flavor, image, disk, spot):
        args = {}
        if disk == "cloud_essd":
            args["SystemDisk.PerformanceLevel"] = "PL0"
        if spot:
            args.update(SpotStrategy="SpotAsPriceGo", SpotDuration=0)
        else:
            args.update(PriceUnit="Hour", Period=1)
        data = self.rpc("DescribePrice", ZoneId=zone, ResourceType="instance", InstanceType=flavor,
                        ImageId=image, ChargeType="PostPaid", InstanceNetworkType="vpc",
                        InternetChargeType="PayByTraffic", **{"SystemDisk.Category": disk, "SystemDisk.Size": 40},
                        **args)
        price = data.get("PriceInfo", {}).get("Price", {})
        return money(price.get("TradePrice"), price.get("Currency"))

    def network(self, prefix, zone, public_key, ssh_cidr):
        check_running()
        vpc = self.rpc("CreateVpc", "vpc", VpcName=prefix, CidrBlock=NETWORK,
                       ClientToken=uuid.uuid4().hex)["VpcId"]
        check_running()
        self.wait_network("DescribeVpcs", "Vpcs.Vpc", "VpcId", vpc)
        switch = self.rpc("CreateVSwitch", "vpc", VSwitchName=prefix, ZoneId=zone, VpcId=vpc, CidrBlock=SUBNET,
                          ClientToken=uuid.uuid4().hex)["VSwitchId"]
        check_running()
        self.wait_network("DescribeVSwitches", "VSwitches.VSwitch", "VSwitchId", switch)
        group = self.rpc("CreateSecurityGroup", VpcId=vpc, SecurityGroupName=prefix,
                         ClientToken=uuid.uuid4().hex)["SecurityGroupId"]
        for port, cidr in [(22, ssh_cidr), (8086, SUBNET), *((port, SUBNET) for port in PORTS.values())]:
            check_running()
            self.rpc("AuthorizeSecurityGroup", SecurityGroupId=group, IpProtocol="tcp",
                     PortRange=f"{port}/{port}", SourceCidrIp=cidr, Policy="accept")
        return switch, group

    def wait_network(self, action, path, key, resource):
        for _ in range(20):
            check_running()
            rows = nested(self.rpc(action, "vpc", **{key: resource}), path)
            if rows and rows[0].get("Status") == "Available":
                return
            time.sleep(3)
        raise Failure(f"Alibaba {key} did not become available")

    def launch(self, plan, prefix, network, public_key):
        switch, group = network
        disk = {"SystemDisk.Category": plan.disk, "SystemDisk.Size": 40}
        if plan.disk == "cloud_essd":
            disk["SystemDisk.PerformanceLevel"] = "PL0"
        spot = {"SpotDuration": 0} if plan.spot else {}
        expiration = (utc() + timedelta(minutes=60)).strftime("%Y-%m-%dT%H:%M:%SZ")
        result = self.rpc("RunInstances", ImageId=plan.image, InstanceType=plan.flavor,
                          VSwitchId=switch, SecurityGroupId=group, Amount=1, MinAmount=1,
                          InstanceName=f"{prefix}-{plan.target.name}", InstanceChargeType="PostPaid",
                          SpotStrategy="SpotAsPriceGo" if plan.spot else "NoSpot",
                          ZoneId=plan.zone, IoOptimized="optimized", InternetChargeType="PayByTraffic",
                          InternetMaxBandwidthOut=100 if plan.target.seed else 5,
                          InternetMaxBandwidthIn=100 if plan.target.seed else 10,
                          AutoReleaseTime=expiration, ClientToken=uuid.uuid4().hex,
                          UserData=base64.b64encode(cloud_init(public_key).encode()).decode(),
                          **{"Tag.1.Key": PREFIX, "Tag.1.Value": prefix}, **disk, **spot)
        return result["InstanceIdSets"]["InstanceIdSet"][0]

    def machine(self, plan, server):
        rows = nested(self.rpc("DescribeInstances", InstanceIds=json.dumps([server])), "Instances.Instance")
        for row in rows:
            public = nested(row, "PublicIpAddress.IpAddress")
            private = nested(row, "VpcAttributes.PrivateIpAddress.IpAddress")
            if row.get("Status") == "Running" and public and private:
                return Machine(plan, server, private[0], public[0])
        return None

    def resources(self, kind, prefix):
        action, path, key, name = {
            "instances": ("DescribeInstances", "Instances.Instance", "InstanceId", "InstanceName"),
            "groups": ("DescribeSecurityGroups", "SecurityGroups.SecurityGroup", "SecurityGroupId", "SecurityGroupName"),
            "subnets": ("DescribeVSwitches", "VSwitches.VSwitch", "VSwitchId", "VSwitchName"),
            "vpcs": ("DescribeVpcs", "Vpcs.Vpc", "VpcId", "VpcName"),
        }[kind]
        service = "vpc" if kind in ("subnets", "vpcs") else "ecs"
        return [row[key] for row in self.pages(action, path, service) if is_owned(row, prefix, name)]

    def delete(self, kind, resource):
        action, key = {"instances": ("DeleteInstance", "InstanceId"), "groups": ("DeleteSecurityGroup", "SecurityGroupId"),
                       "subnets": ("DeleteVSwitch", "VSwitchId"), "vpcs": ("DeleteVpc", "VpcId")}[kind]
        values = {"Force": "true"} if kind == "instances" else {}
        self.rpc(action, "vpc" if kind in ("subnets", "vpcs") else "ecs", retry=False, **{key: resource}, **values)


class Huawei:
    name = "huawei"

    def __init__(self, region, keys):
        self.region = region
        self.key, self.secret = keys
        self.project = None
        data = self.request("iam", "GET", "/v3/auth/projects")
        projects = [item["id"] for item in data["projects"]
                    if item.get("name") == region and item.get("enabled", True)]
        if len(projects) != 1:
            raise Failure(f"Huawei IAM did not return a unique project for {region}")
        self.project = projects[0]
        self.eips = {}
        self.eip_ids = set()
        self.volume_ids = set()

    def request(self, service, method, path, params=None, body=None, retry=None):
        endpoint = f"{service}.myhuaweicloud.com" if service in ("iam", "bss") else (
            f"{service}.{self.region}.myhuaweicloud.com")
        path = path.format(project=self.project)
        query = query_string(params or {})
        data = json.dumps(body, separators=(",", ":")).encode() if body is not None else b""

        def request():
            headers = huawei_sign(method, endpoint, path, query, data, self.key, self.secret,
                                  utc().strftime("%Y%m%dT%H%M%SZ"), self.project if service != "bss" else None)
            url = "https://" + endpoint + path + ("?" + query if query else "")
            return Request(url, data if body is not None else None, headers, method=method)

        # The URI can contain project and resource IDs. Error reports only need the service and method.
        return api_request(request, f"Huawei {service} {method}", method == "GET" if retry is None else retry)

    def pages(self, service, path, key, **params):
        limit = 100
        seen = set()
        while True:
            result = self.request(service, "GET", path, dict(params, limit=limit))
            rows = result.get(key, [])
            yield from rows
            if not rows:
                return
            marker = result.get("page_info", {}).get("next_marker")
            links = result.get(key + "_links") or result.get("links") or []
            if isinstance(links, list):
                for link in links:
                    if link.get("rel") == "next":
                        marker = parse_qs(urlsplit(link["href"]).query).get("marker", [marker])[0]
            if not marker and len(rows) < limit:
                return
            marker = unquote(marker) if marker else rows[-1]["id"]
            if marker in seen:
                raise Failure(f"Huawei {service} repeated its page marker")
            seen.add(marker)
            params["marker"] = marker

    def plans(self, targets):
        zones = self.request("ecs", "GET", "/v2.1/{project}/os-availability-zone")["availabilityZoneInfo"]
        stock = {}
        for row in zones:
            zone = row["zoneName"]
            if not row["zoneState"]["available"]:
                continue
            flavors = self.request("ecs", "GET", "/v1/{project}/cloudservers/flavors",
                                   {"availability_zone": zone})["flavors"]
            stock[zone] = [flavor for flavor in flavors if int(flavor["vcpus"]) == 4 and int(flavor["ram"]) == 8192]
        choices = {}
        for target in targets:
            flavors = r"(?:c|s|ac|sn)\d+[a-z]*\." if target.arch == "amd64" else r"kc[12]\."
            available = {}
            for zone, rows in stock.items():
                for flavor in rows:
                    spec = flavor["id"]
                    extra = flavor.get("os_extra_specs", {})
                    overrides = dict(re.findall(r"([\w-]+)\((\w+)\)", extra.get("cond:operation:az", "")))
                    status = overrides.get(zone, extra.get("cond:operation:status", "normal"))
                    if (re.match(flavors, spec) and status in ("normal", "promotion")
                            and "prepaid" != extra.get("cond:operation:charge", "").lower()):
                        available.setdefault(zone, set()).add(spec)
            if not available:
                raise Failure(f"Huawei has no in-stock 4C8G flavor for {target.name}")
            choices[target] = available

        images = []
        for image_type in ("market", "gold"):
            for image in self.pages("ims", "/v2/cloudimages", "images", __imagetype=image_type,
                                    __platform="KylinOS", status="active"):
                market = image_type == "market" or image.get("__imagetype") == "market"
                if not market or str(image.get("is_charge", "")).lower() == "false":
                    images.append(image)
        image_ids = {}
        for target in targets:
            image = choose_kylin_image(images, target.arch)
            if not image:
                raise Failure(f"Huawei has no matching free Kylin image for {target.name}")
            image_ids[target] = image

        shared_zones = set(stock).intersection(*(available.keys() for available in choices.values()))
        quotes = {target: {
            zone: min((self.rate(spec, zone), spec) for spec in sorted(specs))
            for zone, specs in available.items() if not shared_zones or zone in shared_zones
        } for target, available in choices.items()}
        shared_zone = min(shared_zones, key=lambda zone: (sum(offers[zone][0] for offers in quotes.values()), zone),
                          default=None)
        result = []
        for target, offers in quotes.items():
            zone = shared_zone or min(offers, key=lambda zone: (offers[zone], zone))
            price, spec = offers[zone]
            result.append(Plan(target, self.region, zone, image_ids[target], spec, "GPSSD", price, price, False))
        return result

    def rate(self, flavor, zone):
        products = []
        for ident, service, resource, spec in (("ecs", "ec2", "vm", flavor + ".linux"),
                                                ("disk", "ebs", "volume", "GPSSD"),
                                                ("ip", "vpc", "ip", "5_bgp")):
            item = {"id": ident, "cloud_service_type": "hws.service.type." + service,
                    "resource_type": "hws.resource.type." + resource, "resource_spec": spec,
                    "region": self.region, "usage_factor": "Duration", "usage_value": 1,
                    "usage_measure_id": 4, "subscription_num": 1}
            if ident == "ecs":
                item["available_zone"] = zone
            if ident == "disk":
                item.update(resource_size=40, size_measure_id=17)
            products.append(item)
        result = self.request("bss", "POST", "/v2/bills/ratings/on-demand-resources",
                              body={"project_id": self.project, "product_infos": products,
                                    "inquiry_precision": 1}, retry=True)
        if {rating.get("id") for rating in result.get("product_rating_results", [])} != {"ecs", "disk", "ip"}:
            raise Failure("Huawei quote did not cover ECS, disk and EIP")
        return money(result.get("amount"), result.get("currency"))

    def network(self, prefix, zone, public_key, ssh_cidr):
        check_running()
        vpc = self.request("vpc", "POST", "/v1/{project}/vpcs",
                           body={"vpc": {"name": prefix, "cidr": NETWORK}})["vpc"]["id"]
        check_running()
        subnet = self.request("vpc", "POST", "/v1/{project}/subnets",
                              body={"subnet": {"name": prefix, "cidr": SUBNET, "gateway_ip": "172.26.1.1",
                                               "vpc_id": vpc, "dhcp_enable": True}})["subnet"]["id"]
        check_running()
        group = self.request("vpc", "POST", "/v1/{project}/security-groups",
                             body={"security_group": {"name": prefix, "vpc_id": vpc}})["security_group"]["id"]
        for port, cidr in [(22, ssh_cidr), (8086, SUBNET), *((port, SUBNET) for port in PORTS.values())]:
            check_running()
            self.request("vpc", "POST", "/v1/{project}/security-group-rules", body={"security_group_rule": {
                "security_group_id": group, "direction": "ingress", "ethertype": "IPv4", "protocol": "tcp",
                "port_range_min": port, "port_range_max": port, "remote_ip_prefix": cidr}})
        check_running()
        self.request("ecs", "POST", "/v2.1/{project}/os-keypairs",
                     body={"keypair": {"name": prefix, "public_key": public_key}})
        return vpc, subnet, group

    def launch(self, plan, prefix, network, public_key):
        vpc, subnet, group = network
        name = f"{prefix}-{plan.target.name}"
        ip = self.request("vpc", "POST", "/v1/{project}/publicips", body={
            "publicip": {"type": "5_bgp", "alias": name},
            "bandwidth": {"name": name, "size": 100, "share_type": "PER", "charge_mode": "traffic"},
        })["publicip"]
        self.eip_ids.add(ip["id"])
        check_running()
        result = self.request("ecs", "POST", "/v1.1/{project}/cloudservers", body={"server": {
            "name": name, "imageRef": plan.image, "flavorRef": plan.flavor, "vpcid": vpc,
            "nics": [{"subnet_id": subnet}], "security_groups": [{"id": group}],
            "root_volume": {"volumetype": plan.disk, "size": 40}, "key_name": prefix,
            "publicip": {"id": ip["id"]}, "availability_zone": plan.zone, "count": 1,
            "extendparam": {"chargingMode": "postPaid"}, "server_tags": [{"key": PREFIX, "value": prefix}],
            "user_data": base64.b64encode(cloud_init(public_key).encode()).decode(),
        }})
        if "job_id" in result:
            job = self.job(result["job_id"], cancellable=True)
            entities = job.get("entities", {})
            ids = [sub.get("entities", {}).get("server_id") for sub in entities.get("sub_jobs", [])]
            ids = result.get("serverIds") or [server for server in ids if server] or [entities.get("server_id")]
        else:
            ids = result.get("serverIds", [])
        if not ids or not ids[0]:
            raise Failure(f"Huawei did not return a server ID for {plan.target.name}")
        self.eips[ids[0]] = ip["public_ip_address"]
        return ids[0]

    def job(self, job_id, cancellable=False):
        for _ in range(60):
            if cancellable:
                check_running()
            result = self.request("ecs", "GET", "/v1/{project}/jobs/" + enc(job_id))
            state = result["status"].upper()
            if state == "SUCCESS":
                return result
            if state in ("FAIL", "FAILED", "ERROR"):
                raise Failure(f"Huawei job {job_id} failed")
            time.sleep(3)
        raise Failure(f"Huawei job {job_id} did not finish")

    def machine(self, plan, server):
        row = self.request("ecs", "GET", "/v2.1/{project}/servers/" + enc(server))["server"]
        self.volume_ids.update(volume["id"] for volume in row.get("os-extended-volumes:volumes_attached", []))
        if row.get("status") == "ERROR":
            raise Failure(f"Huawei server {plan.target.name} entered ERROR")
        for addresses in row.get("addresses", {}).values():
            for address in addresses:
                if (row.get("status") == "ACTIVE" and address["version"] == 4
                        and address["OS-EXT-IPS:type"] == "fixed"):
                    return Machine(plan, server, address["addr"], self.eips[server])
        return None

    def resources(self, kind, prefix):
        if kind == "keys":
            data = self.request("ecs", "GET", "/v2.1/{project}/os-keypairs")["keypairs"]
            return [row["keypair"]["name"] for row in data if is_owned(row["keypair"], prefix)]
        service, path, field, name = {
            "instances": ("ecs", "/v1.1/{project}/cloudservers/detail", "servers", "name"),
            "eips": ("vpc", "/v1/{project}/publicips", "publicips", "alias"),
            "volumes": ("evs", "/v3/{project}/volumes/detail", "volumes", "name"),
            "groups": ("vpc", "/v1/{project}/security-groups", "security_groups", "name"),
            "subnets": ("vpc", "/v1/{project}/subnets", "subnets", "name"),
            "vpcs": ("vpc", "/v1/{project}/vpcs", "vpcs", "name"),
        }[kind]
        related = {"eips": self.eip_ids, "volumes": self.volume_ids}.get(kind, set())
        rows = [row for row in self.pages(service, path, field)
                if row["id"] in related or is_owned(row, prefix, name)]
        if kind == "instances":
            self.volume_ids.update(volume["id"] for row in rows for volume in row.get("volumes_attached", []))
        return [(row["vpc_id"], row["id"]) if kind == "subnets" else row["id"] for row in rows]

    def delete(self, kind, resource):
        if kind == "instances":
            result = self.request("ecs", "POST", "/v1/{project}/cloudservers/delete", body={
                "servers": [{"id": resource}], "delete_publicip": True, "delete_volume": True})
            if result.get("job_id"):
                self.job(result["job_id"])
            return
        service, path = {
            "eips": ("vpc", "/v1/{project}/publicips/"),
            "volumes": ("evs", "/v3/{project}/volumes/"),
            "groups": ("vpc", "/v1/{project}/security-groups/"),
            "subnets": ("vpc", "/v1/{project}/vpcs/"),
            "vpcs": ("vpc", "/v1/{project}/vpcs/"),
            "keys": ("ecs", "/v2.1/{project}/os-keypairs/"),
        }[kind]
        if kind == "subnets":
            path += enc(resource[0]) + "/subnets/" + enc(resource[1])
        else:
            path += enc(resource)
        self.request(service, "DELETE", path)


def destroy(client, prefix, pause=time.sleep, grace=False):
    kinds = ["instances", "groups", "subnets", "vpcs"]
    if client.name == "huawei":
        kinds = ["instances", "eips", "volumes", "groups", "subnets", "vpcs", "keys"]
    remaining = {}
    errors = []
    zero_passes = 0
    for attempt in range(16):
        errors = []
        remaining = {}
        for kind in kinds:
            try:
                resources = client.resources(kind, prefix)
                remaining[kind] = len(resources)
                for resource in resources:
                    try:
                        client.delete(kind, resource)
                    except Failure as error:
                        if not isinstance(error, APIError) or error.status != 404:
                            errors.append(str(error))
            except (Failure, KeyError, ValueError, TypeError) as error:
                remaining[kind] = None
                errors.append(str(error) if isinstance(error, Failure) else f"Invalid {kind} inventory response")
        if all(count == 0 for count in remaining.values()):
            zero_passes += 1
            if zero_passes == (3 if grace else 2):
                return {"remaining": remaining, "errors": []}
        else:
            zero_passes = 0
        if attempt < 15:
            pause(10)
    return {"remaining": remaining, "errors": errors or ["Cloud inventory did not converge to zero"]}


# Python 3.6 is sufficient on the remote hosts (including CentOS 7).
RANGE_SERVER = r"""
import http.server
import os
import re
import socketserver
import sys
from pathlib import Path

class Handler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def send_head(self):
        path = Path(self.translate_path(self.path)).resolve()
        try:
            path.relative_to(Path.cwd())
        except ValueError:
            self.send_error(404)
            return None
        parts = path.relative_to(Path.cwd()).parts
        if not path.exists() and parts[:1] == ("pkgs",) and len(sys.argv) > 3:
            from urllib.parse import quote
            self.send_response(307)
            self.send_header("Location", sys.argv[3] + "/" + "/".join(quote(part, safe="") for part in parts))
            self.send_header("Content-Length", "0")
            self.end_headers()
            return None
        permitted = path.is_file() and not any(p.startswith(".") for p in parts)
        if not permitted:
            self.send_error(404)
            return None
        stream = path.open("rb")
        size = os.fstat(stream.fileno()).st_size
        start, end = 0, size - 1
        value = self.headers.get("Range")
        if value:
            match = re.fullmatch(r"bytes=(\d*)-(\d*)", value)
            if match and (match[1] or match[2]):
                if match[1]:
                    start = int(match[1])
                    end = min(end, int(match[2])) if match[2] else end
                else:
                    start = max(0, size - int(match[2]))
            if not match or start > end or not (match[1] or match[2]):
                stream.close()
                self.send_response(416)
                self.send_header("Content-Range", "bytes */{}".format(size))
                self.send_header("Content-Length", "0")
                self.end_headers()
                return None
        self.send_response(206 if value else 200)
        self.send_header("Content-Type", self.guess_type(str(path)))
        self.send_header("Accept-Ranges", "bytes")
        self.send_header("Content-Length", str(end - start + 1))
        if value:
            self.send_header("Content-Range", "bytes {}-{}/{}".format(start, end, size))
        self.end_headers()
        stream.seek(start)
        self.remaining = end - start + 1
        return stream

    def copyfile(self, source, output):
        while self.remaining:
            data = source.read(min(self.remaining, 1024 * 1024))
            if not data:
                break
            output.write(data)
            self.remaining -= len(data)

class Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

os.chdir(sys.argv[2])
Server((sys.argv[1], 8086), Handler).serve_forever()
"""


REMOTE_CHECKS = r"""
import grp
import json
import os
from pathlib import Path
import pwd
import re
import stat
import subprocess
import sys
import zipfile

home = Path("/opt/cndbgo")
work = Path("/opt/cndbgo-release-test")
state = home / ".state"
ports = {"dm8": 5236, "kingbase": 54321, "vastbase": 54322, "highgo": 5866}
users = ("cndbgo-dm", "cndbgo-kb", "cndbgovb", "cndbgo-hg", "cndbgo-vb", "dmdba")
baselines = [Path("/etc") / directory / "99-cndbgo.conf" for directory in
             ("sysctl.d", "security/limits.d", "systemd/logind.conf.d")]
license_file = home / "license/highgo/license.dat"

def expect(value, label):
    if not value:
        sys.exit(label)

def output(*args):
    return subprocess.check_output(args, universal_newlines=True)

def active(db):
    return subprocess.call(["systemctl", "is-active", "--quiet", "cndbgo-" + db + ".service"]) == 0

def listening(port):
    return any(fields[3].endswith(":" + str(port))
               for fields in (line.split() for line in output("ss", "-H", "-ltn").splitlines()) if len(fields) >= 5)

def installed():
    for db, port in ports.items():
        expect(active(db), db + " service inactive")
        expect(listening(port), db + " port not listening")
    expect(all(path.is_file() and path.stat().st_size > 0 for path in baselines), "OS baseline")
    expect(license_file.is_file() and stat.S_IMODE(license_file.stat().st_mode) == 0o600, "License mode")
    for db in ports:
        path = state / (db + ".credentials")
        expect(stat.S_IMODE(path.stat().st_mode) == 0o600, db + " credentials mode")
        cred = json.loads(path.read_text())
        record = json.loads((state / (db + ".json")).read_text())
        see = record["tuning"].get("edition") == "see"
        user = {"dm8": "SYSDBA", "kingbase": "system", "vastbase": "cndbgovb",
                "highgo": "sysdba" if see else "highgo"}[db]
        expect(bool(cred.get(user)), db + " missing administrator credential")
        if db == "vastbase":
            expect(cred.get("vbadmin") == cred[user], "Vastbase remote administrator credential differs")
        print("{}: systemd active, TCP {}, credentials mode 0600".format(db, ports[db]))
        if db == "dm8":
            continue
        data = Path(record.get("data_dir") or "/data/cndbgo/" + db)
        name = "sys_hba.conf" if db == "kingbase" else "pg_hba.conf"
        remote = {"kingbase": "scram-sha-256", "vastbase": "sha256",
                  "highgo": "sm3" if see else "scram-sha-256"}[db]
        loopback = remote if db == "vastbase" or see else "trust"
        socket = "trust" if db == "vastbase" else loopback
        rows = [line.partition("#")[0].split() for line in (data / name).read_text().splitlines()]
        expect([row for row in rows if row] == [
            ["local", "all", "all", socket],
            ["host", "all", "all", "127.0.0.1/32", loopback],
            ["host", "all", "all", "::1/128", loopback],
            ["host", "all", "all", "0.0.0.0/0", remote],
            ["host", "all", "all", "::/0", remote],
        ], db + " HBA policy")
        config = data / ("kingbase.conf" if db == "kingbase" else "postgresql.conf")
        listen = re.findall(r"^\s*listen_addresses\s*=\s*'([^']*)'", config.read_text(), re.M)
        expect(listen and listen[-1] == "*", db + " listen_addresses")
        print("{}: {} verified, IPv4 and IPv6 use {}; listen_addresses = '*'".format(db, name, remote))

def empty(require_license):
    units = output("systemctl", "list-unit-files", "--no-legend")
    loaded = output("systemctl", "list-units", "--all", "--no-legend", "--plain")
    for db, port in ports.items():
        expect(not listening(port) and "cndbgo-" + db + ".service" not in units + loaded, db + " service residue")
        expect(not (home / db).exists() and not (Path("/data/cndbgo") / db).exists(), db + " files")
        expect(not (state / (db + ".credentials")).exists() and not (state / (db + ".json")).exists(),
               db + " state")
    for pid in Path("/proc").glob("[0-9]*"):
        try:
            exe = os.readlink(str(pid / "exe"))
        except OSError:
            continue
        expect(not any(exe.startswith(str(home / db) + "/") for db in ports), "Residual process")
    cache = home / ".cache"
    expect(not cache.exists() or not any(cache.iterdir()), "Package cache residue")
    expect(not any(path.exists() for path in baselines), "OS baseline residue")
    retained = license_file.is_file()
    if require_license:
        expect(retained, "License did not survive purge")
    for name in users:
        expect(not any(entry.pw_name == name for entry in pwd.getpwall()), name + " account residue")
        expect(not any(entry.gr_name == name for entry in grp.getgrall()), name + " group residue")
    print("No cndbgo database ports, units, processes, app or data directories, cache, OS baseline or accounts remain.")
    print("HighGo license: " + ("retained" if retained else "not staged"))

def drivers():
    patterns = {"dm8": r"dmjdbcdriver", "kingbase": r"kingbase8",
                "vastbase": r"vastbase|opengauss|postgresql|jdbc",
                "highgo": r"highgo|hgdb|postgresql|jdbc"}
    for db, pattern in patterns.items():
        choices = []
        for file in (home / db).rglob("*.jar"):
            if not re.search(pattern, file.name, re.I) or re.search(r"sources|javadoc", file.name, re.I):
                continue
            try:
                with zipfile.ZipFile(str(file)) as jar:
                    classes = jar.namelist()
                    for entry in classes:
                        if re.fullmatch(r"(dm/jdbc/driver|com/kingbase8|com/vastbase|com/highgo|org/postgresql|org/opengauss)(/[\w]+)?/Driver\.class", entry):
                            driver = entry[:-6].replace("/", ".")
                            priority = (driver.startswith(("dm.", "com.")), "jdk" not in file.name.lower(),
                                        "16" in file.name or "18" in file.name, file.name, driver)
                            choices.append((priority, file, driver))
            except zipfile.BadZipFile:
                continue
        if choices:
            _, source, driver = max(choices)
            target = work / "public" / "jdbc" / (db + ".jar")
            target.parent.mkdir(parents=True, exist_ok=True)
            import shutil
            shutil.copyfile(str(source), str(target))
            print(db, driver)

action = sys.argv[1]
if action == "installed":
    installed()
elif action == "stopped":
    for db, port in ports.items():
        expect(not listening(port) and not active(db), db + " did not stop")
        print("{}: service stopped and TCP {} closed".format(db, port))
elif action == "purged":
    empty(sys.argv[2] == "1")
elif action == "catalog":
    result = json.load(sys.stdin)
    expect(result["host"]["arch"] == sys.argv[2], "Unexpected instance architecture")
    rows = result["engines"]
    expect({row["engine"] for row in rows} == set(ports), "Missing engines")
    expect(all(row.get("match") and row["availability"] == "可安装" for row in rows), "Unmatched database media")
elif action == "drivers":
    drivers()
"""


JAVA_PROBE = r"""
import java.io.*;
import java.nio.charset.StandardCharsets;
import java.sql.*;
import java.util.Properties;
import java.util.UUID;

public class ReleaseJdbc {
    private static void check(Statement sql, String query, int expected) throws SQLException {
        try (ResultSet row = sql.executeQuery(query)) {
            if (!row.next() || row.getInt(1) != expected || row.next()) {
                throw new SQLException("unexpected result", "HY000");
            }
        }
    }

    public static void main(String[] args) throws Exception {
        BufferedReader input = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        String user = input.readLine();
        String password = input.readLine();
        Class.forName(args[0]);
        DriverManager.setLoginTimeout(12);
        Properties props = new Properties();
        props.setProperty("user", user);
        props.setProperty("password", password);
        String table = "cndbgo_jdbc_" + UUID.randomUUID().toString().replace("-", "").substring(0, 12);
        long start = System.nanoTime();
        String version;
        try {
            try (Connection connection = DriverManager.getConnection(args[1], props);
                 Statement sql = connection.createStatement()) {
                sql.setQueryTimeout(15);
                check(sql, args[2].equals("dm8") ? "SELECT 1 FROM DUAL" : "SELECT 1", 1);
                sql.executeUpdate("CREATE TABLE " + table + " (id INTEGER)");
                try {
                    sql.executeUpdate("INSERT INTO " + table + " VALUES (741035)");
                    check(sql, "SELECT id FROM " + table, 741035);
                } finally {
                    sql.executeUpdate("DROP TABLE " + table);
                }
                version = connection.getMetaData().getDatabaseProductVersion();
            }
        } catch (SQLException error) {
            String state = error.getSQLState();
            System.err.println("SQLState " + (state != null && state.matches("[A-Z0-9]{5}") ? state : "unknown"));
            System.exit(1);
            return;
        }
        props.setProperty("password", "Wrong" + UUID.randomUUID().toString().substring(0, 18) + "_9#");
        try (Connection anonymous = DriverManager.getConnection(args[1], props)) {
            System.err.println("Invalid password was accepted");
            System.exit(1);
        } catch (SQLException rejected) {
            String state = rejected.getSQLState();
            boolean authenticationError = state != null && state.startsWith("28");
            if (!authenticationError && !(args[2].equals("dm8") && rejected.getErrorCode() == -2501)) {
                System.err.println("Invalid-password probe did not return an authentication error");
                System.exit(1);
            }
        }
        System.out.println((System.nanoTime() - start) / 1000000L);
        System.out.println(version.replaceAll("[\\r\\n\\t]+", " "));
        System.out.println("Wrong password rejected");
    }
}
"""


REMOTE_TOOLS = r"""
export PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export TMPDIR=/opt/cndbgo-release-test/tmp
export TMP="$TMPDIR" TEMP="$TMPDIR" PYTHONDONTWRITEBYTECODE=1
cd /opt/cndbgo-release-test
install -d -m 0700 tmp
packages() {
    if command -v apt-get >/dev/null; then
        DEBIAN_FRONTEND=noninteractive apt-get -qq -y install "$@"
    elif command -v dnf >/dev/null; then
        dnf -q -y install "$@"
    else
        yum -q -y install "$@"
    fi
}
"""

REMOTE_PREPARE = REMOTE_TOOLS + r"""
if command -v apt-get >/dev/null; then
    apt-get -qq update
elif [ -f /etc/centos-release ] && grep -q 'release 7' /etc/centos-release; then
    # CentOS 7 live mirrors have been retired.
    sed -i -E 's/^mirrorlist=/#mirrorlist=/;s@^#?baseurl=http://mirror.centos.org/centos/\$releasever@baseurl=https://vault.centos.org/7.9.2009@' /etc/yum.repos.d/CentOS-Base.repo
fi
if ! command -v python3 >/dev/null; then
    packages python3 curl
elif ! command -v curl >/dev/null; then
    packages curl
fi
"""

REMOTE_JAVA = REMOTE_TOOLS + r"""
if ! command -v javac >/dev/null; then
    if command -v apt-get >/dev/null; then
        packages openjdk-17-jdk-headless || packages openjdk-11-jdk-headless || packages openjdk-8-jdk-headless
    else
        packages java-17-openjdk-devel || packages java-11-openjdk-devel || packages java-1.8.0-openjdk-devel
    fi
fi
javac -encoding UTF-8 -source 8 -target 8 ReleaseJdbc.java
"""

NATIVE_SQL = REMOTE_TOOLS + r"""
run_sql() {
    case "$1" in
        dm8) printf 'CONNECT / AS SYSDBA\nWHENEVER SQLERROR EXIT SQL.SQLCODE\nSET LINESHOW OFF\n%s\nEXIT\n' "$sql" |
            disql /nolog ;;
        kingbase) printf '%s\n' "$sql" | ksql -X -v ON_ERROR_STOP=1 -At ;;
        vastbase) printf '%s\n' "$sql" | vsql -X -v ON_ERROR_STOP=1 -At ;;
        highgo) printf '%s\n' "$sql" | psql -X -v ON_ERROR_STOP=1 -At ;;
    esac
}
for db in "$@"; do
    table=cndbgo_native_${RANDOM}_${RANDOM}
    sql="CREATE TABLE $table (id INTEGER);
INSERT INTO $table VALUES (741035);
SELECT id FROM $table;
DROP TABLE $table;"
    status=0
    result=$(run_sql "$db") || status=$?
    if ((status)); then
        printf '[%s] native SQL client failed (exit %s)\n%s\n' "$db" "$status" "$result" >&2
        exit "$status"
    fi
    if ! grep -Eq '^[[:space:]]*741035[[:space:]]*$' <<<"$result"; then
        printf '[%s] native SQL result mismatch\n%s\n' "$db" "$result" >&2
        exit 1
    fi
    if [[ "$db" == vastbase ]]; then
        status=0
        result=$(printf 'SELECT 741035;\n' | su - cndbgovb -c 'vsql -X -v ON_ERROR_STOP=1 -At') || status=$?
        if ((status)); then
            printf '[vastbase] cndbgovb client failed (exit %s)\n%s\n' "$status" "$result" >&2
            exit "$status"
        fi
        if ! grep -Eq '^[[:space:]]*741035[[:space:]]*$' <<<"$result"; then
            printf '[vastbase] cndbgovb SQL result mismatch\n%s\n' "$result" >&2
            exit 1
        fi
    fi
    printf '[%s] SELECT 741035 OK\n' "$db"
done
"""

FALLBACK_JARS = {
    "dm8": ("dm.jdbc.driver.DmDriver", "com/dameng/DmJdbcDriver18/8.1.3.140/DmJdbcDriver18-8.1.3.140.jar"),
    "kingbase": ("com.kingbase8.Driver", "cn/com/kingbase/kingbase8/9.0.1/kingbase8-9.0.1.jar"),
    "vastbase": ("org.opengauss.Driver", "org/opengauss/opengauss-jdbc/5.0.0/opengauss-jdbc-5.0.0.jar"),
    "highgo": ("org.postgresql.Driver", "org/postgresql/postgresql/42.7.8/postgresql-42.7.8.jar"),
}
HIGHGO_SM3_JAR = ("com.highgo.jdbc.Driver", "com/highgo/HgdbJdbc/6.2.5/HgdbJdbc-6.2.5.jar")
JDBC_NAMES = {"dm8": "DAMENG", "kingbase": "test", "vastbase": "vastbase", "highgo": "highgo"}
JDBC_PROTOCOLS = {"dm": "dm", "kingbase8": "kingbase8", "vastbase": "vastbase",
                  "highgo": "highgo", "postgresql": "postgresql", "opengauss": "opengauss"}


def jdbc_url(db, driver, private, certificate=None):
    family = driver.split(".")[1 if driver.startswith(("com.", "org.")) else 0]
    protocol = JDBC_PROTOCOLS[family]
    database = "" if db == "dm8" else "/" + JDBC_NAMES[db]
    ssl = "?sslmode=verify-ca&sslrootcert=" + enc(certificate) if certificate else ""
    return f"jdbc:{protocol}://{private}:{PORTS[db]}{database}{ssl}"


def write_json(path, data):
    staging = path.with_suffix(".partial")
    staging.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    staging.replace(path)


MEDIA_MAJORS = {"dm8": ("dm8",), "kingbase": ("v9", "v8"),
                "vastbase": ("v3.0", "v2.2"), "highgo": ("v9.0", "v4.5")}
HIGHGO_MAJORS = {"enterprise": "v9.0", "see": "v4.5"}
MEDIA_FAMILIES = {"kylin": "kylin", "openeuler": "euler", "rocky": "rhel",
                  "centos": "rhel", "rhel": "rhel", "almalinux": "rhel", "ol": "rhel",
                  "anolis": "rhel", "ubuntu": "debian", "debian": "debian", "uos": "debian",
                  "sles": "suse", "suse": "suse", "sle_hpc": "suse", "opensuse": "suse",
                  "opensuse-leap": "suse", "opensuse-tumbleweed": "suse"}
MEDIA_DIGEST = re.compile(r"[0-9a-f]{64}")


def sha256_file(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def mirror_request(source, locator, headers=None):
    url = mirror_url(source) + "/" + quote(locator, safe="/")
    return Request(url, headers={"User-Agent": USER_AGENT, **(headers or {})})


def validate_media_manifest(manifest):
    if not isinstance(manifest, dict) or type(manifest.get("schema")) is not int or manifest["schema"] != 1:
        raise ValueError("Unsupported manifest schema")
    licenses, packages = manifest.get("licenses"), manifest.get("packages")
    if not isinstance(licenses, dict) or not isinstance(packages, list):
        raise ValueError("Missing manifest tables")
    for db in PORTS:
        license_url = licenses.get(db, "")
        url = urlsplit(license_url) if isinstance(license_url, str) else None
        if url is None or url.scheme != "https" or not url.hostname:
            raise ValueError(f"Invalid license URL for {db}")
    seen = set()
    for entry in packages:
        if not isinstance(entry, dict):
            raise ValueError("Invalid manifest entry")
        locator = entry.get("path")
        if (not isinstance(locator, str) or not re.fullmatch(r"pkgs/[-A-Za-z0-9_./]+", locator) or
                any(part in ("", ".", "..") for part in locator.split("/")) or locator in seen):
            raise ValueError("Invalid or duplicate media path")
        seen.add(locator)
        db, arch = entry.get("engine"), entry.get("arch")
        if db not in PORTS or arch not in ("amd64", "arm64", "loongarch64", "sw64"):
            raise ValueError("Invalid media engine or architecture")
        kind = entry.get("format", entry.get("kind"))
        if kind not in ("iso", "tar.gz", "tar.bz2", "rpm", "deb", "bin") or kind != entry.get("kind", kind):
            raise ValueError("Invalid media format")
        entry["format"] = kind
        size, digest = entry.get("size"), entry.get("sha256")
        if ("size" not in entry or "sha256" not in entry or (size is None) != (digest is None) or
                digest is not None and (not isinstance(digest, str) or not MEDIA_DIGEST.fullmatch(digest) or
                                        type(size) is not int or size < 1)):
            raise ValueError("Invalid media size or checksum")
        rules = entry.get("match")
        if not isinstance(rules, dict) or set(rules) - {"exact", "family", "generic"}:
            raise ValueError("Invalid media match")
        for key in ("exact", "family"):
            values = rules.get(key, [])
            if not isinstance(values, list) or any(not isinstance(value, str) for value in values):
                raise ValueError("Invalid media match rule")
        if type(rules.get("generic", False)) is not bool or type(entry.get("priority", 0)) is not int:
            raise ValueError("Invalid media priority or generic match")
        edition = entry.get("edition", "enterprise")
        if edition not in HIGHGO_MAJORS or entry.get("os", "linux") != "linux":
            raise ValueError("Invalid media edition or OS")
        if kind == "bin" and (db != "highgo" or entry.get("edition") != "enterprise"):
            raise ValueError("BIN media requires HighGo enterprise")
        major = entry.get("major")
        if "major" in entry and (major not in MEDIA_MAJORS[db] or
                db == "highgo" and "edition" in entry and major != HIGHGO_MAJORS[edition]):
            raise ValueError("Invalid media major")
        modes = entry.get("modes", [])
        if not isinstance(modes, list) or any(mode not in ("oracle", "mysql", "pg", "sqlserver", "native") for mode in modes):
            raise ValueError("Invalid media mode")
        if not isinstance(entry.get("version", ""), str):
            raise ValueError("Invalid media version")
    return manifest


def fetch_manifest(source):
    for attempt in range(6):
        check_running()
        try:
            with urlopen(mirror_request(source, "manifest.json"), timeout=25) as response:
                data = response.read(2 * 1024 * 1024 + 1)
                if len(data) > 2 * 1024 * 1024:
                    raise ValueError("Oversized manifest")
                if response.length not in (None, 0):
                    raise http.client.IncompleteRead(b"")
            return validate_media_manifest(json.loads(data))
        except (OSError, http.client.HTTPException) as error:
            if isinstance(error, HTTPError):
                error.close()
                if error.code not in (408, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525):
                    raise
            if attempt == 5:
                raise
            time.sleep(min(2 ** attempt, 8))


def media_major(entry):
    if "major" in entry:
        return entry["major"]
    db = entry["engine"]
    if db == "highgo" and "edition" in entry:
        return HIGHGO_MAJORS[entry["edition"]]
    for major in MEDIA_MAJORS[db]:
        if re.match(re.escape(major.lstrip("v")) + r"(?:$|[^0-9])", entry.get("version", "").lower().lstrip("v")):
            return major
    return MEDIA_MAJORS[db][0]


def select_media(manifest, target, db, edition=None):
    release = re.sub(r"^[vV](?=\d)", "", target.version)
    family = MEDIA_FAMILIES.get(target.os)
    if family == "rhel":
        version = re.search(r"\d+", release)
        family = "rhel" + str(int(version[0])) if version else None
    exact = f"{target.os}:{release}"
    major = HIGHGO_MAJORS[edition or "enterprise"] if db == "highgo" else MEDIA_MAJORS[db][0]
    mode = "pg" if db == "highgo" else "oracle"
    candidates = []
    for entry in manifest["packages"]:
        if entry["engine"] != db or entry["arch"] != target.arch or media_major(entry) != major:
            continue
        if db == "highgo" and edition and entry.get("edition", edition) != edition:
            continue
        if entry.get("modes") and mode not in entry["modes"]:
            continue
        rules = entry["match"]
        matches = [len(rule) for rule in rules.get("exact", ()) if exact == rule or exact.startswith(rule + ".")]
        if matches:
            tier, specificity = 3, max(matches)
        elif family and family in rules.get("family", ()):
            tier, specificity = 2, 0
        elif rules.get("generic"):
            tier, specificity = 1, 0
        else:
            continue
        candidates.append(((bool(entry["sha256"]), tier, specificity, entry.get("priority", 0)), entry))
    candidates.sort(key=lambda item: item[0], reverse=True)
    if not candidates or not candidates[0][1]["sha256"]:
        raise Failure(f"{target.name} {db} has no media checksum in the source mirror")
    if len(candidates) > 1 and candidates[0][0] == candidates[1][0]:
        raise Failure(f"{target.name} {db} has ambiguous media in the source mirror")
    return candidates[0][1]


def verify_media(path, target):
    if path.stat().st_size != target["size"] or sha256_file(path) != target["sha256"]:
        raise Failure(f"Media checksum mismatch for {path.name}")


def download_media(source, site, target, check):
    path = site / target["path"]
    path.parent.mkdir(parents=True, exist_ok=True)
    partial = path.with_name(path.name + ".part")
    for attempt in range(4):
        check_running()
        try:
            offset = partial.stat().st_size if partial.exists() else 0
            if offset != target["size"]:
                headers = {"Range": f"bytes={offset}-"} if offset else {}
                with urlopen(mirror_request(source, target["path"], headers), timeout=30) as response:
                    resume = offset and response.status == 206
                    if resume and not response.headers.get("Content-Range", "").startswith(f"bytes {offset}-"):
                        raise Failure("Source mirror returned an unexpected byte range")
                    with partial.open("ab" if resume else "wb") as stream:
                        size = offset if resume else 0
                        while True:
                            check_running()
                            data = response.read(1024 * 1024)
                            if not data:
                                break
                            size += len(data)
                            if size > target["size"]:
                                raise Failure("Source mirror exceeded manifest size")
                            stream.write(data)
            if partial.stat().st_size != target["size"]:
                raise http.client.IncompleteRead(b"")
            check(partial, target)
            partial.replace(path)
            return
        except (OSError, http.client.HTTPException):
            if attempt == 3:
                raise Failure(f"Could not download {path.name} from the source mirror") from None


def prepare_media(args, run, matrix):
    site = run / "mirror"
    (site / "dist").mkdir(parents=True)
    for binary in RELEASE_BINARIES:
        for name in (binary, binary + ".sha256"):
            shutil.copyfile(ROOT / "server/www/dist" / name, site / "dist" / name)
        expected = (site / "dist" / (binary + ".sha256")).read_text().split()
        if expected != [sha256_file(site / "dist" / binary), binary]:
            raise Failure(f"Local release binary checksum mismatch for {binary}")
    shutil.copyfile(ROOT / "server/www/get", site / "get")
    source = args.media_mirror if args.skip_media_upload else args.source_mirror
    try:
        manifest = fetch_manifest(source)
        chosen = {}
        for target in matrix:
            for db in PORTS:
                edition = args.highgo_edition if db == "highgo" else None
                item = select_media(manifest, target, db, edition)
                chosen[item["path"]] = item
        for item in chosen.values():
            if not args.skip_media_upload:
                download_media(source, site, item, verify_media)
        for item in manifest["packages"]:
            if item["path"] not in chosen:
                item.update(size=None, sha256=None)
        write_json(site / "manifest.json", validate_media_manifest(manifest))
    except (OSError, ValueError, TypeError):
        raise Failure("Could not assemble the release mirror from the published manifest and media") from None
    return site


TERMINAL_ESCAPE = re.compile(r"\x1b(?:\][^\x07\x1b]*(?:\x07|\x1b\\)|\[[0-?]*[ -/]*[@-~]|[@-_])")
PASSWORD_CARD_LINE = re.compile(r"(?m)^([ \t│╵|]*)(?:初始密码|密码)(?:[ \t]*[:：=]|[ \t]{2,})[^\n]*")
CREDENTIAL_FIELD = re.compile(
    r"""(?ix)
    (
        (?<![\w-])
        (?:["'](?:sysdba|sysauditor|system|cndbgovb|vbadmin|highgo|syssso|syssao)["']\s*:\s*
        |--(?:password|secret|token)(?:=|[ \t]+)
        |(?:password|passwd|pwd|pgpassword|db[_-]?pass(?:word)?2?|token|secret|authorization|api[_-]?key|
           (?:secret|access)[_ -]?(?:access[_ -]?)?key(?:[_ -]?(?:id|secret))?|
           credentials?|密码|初始密码|口令|凭据|凭证)["']?
           (?:[ \t]*[:：=]\s*|[ \t]{2,}))
    )
    ("(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|[^\r\n]+)
    """
)
PASSWORD_TOKEN = re.compile(r"[A-Za-z0-9_@#%+=,-]{12,}")
ERROR_LINE = re.compile(r"(?i)curl:|SQLState|error|forbidden|denied|failed|failure|timed out|"
                        r"mismatch|unmatched|unexpected|not (?:found|running|listening|survive)|inactive|HBA policy|"
                        r"OS baseline|administrator credential|"
                        r"credentials mode|listen_addresses|license mode|residue|✕|失败|错误|无法")
SENSITIVE_ERROR = re.compile(r"(?i)permission denied|no such file or directory|connection (?:refused|timed out)|"
                             r"host key verification failed|no space left on device|read-only file system")


def redact_output(output, secrets=()):
    text = output.decode("utf-8", errors="replace") if isinstance(output, bytes) else output
    text = TERMINAL_ESCAPE.sub("", text).replace("\r\n", "\n").replace("\r", "\n")
    text = re.sub(r"[\x00-\x08\x0b-\x1f\x7f-\x9f]", "", text)
    text = PASSWORD_CARD_LINE.sub(r"\g<1>***", text)
    for secret in secrets:
        if secret:
            text = text.replace(secret, "***").replace(quote(secret, safe=""), "***")
    text = CREDENTIAL_FIELD.sub(r"\g<1>***", text)
    text = re.sub(r"(://[^\s:/@]+:)[^\s/]+(?=@)", r"\1***", text)

    def mask_token(match):
        token = match[0]
        if all(re.search(group, token) for group in (r"[A-Z]", r"[a-z]", r"[0-9]")):
            return "***"
        return token

    return PASSWORD_TOKEN.sub(mask_token, text).strip("\n")


def last_diagnostics(output, errors, secrets):
    combined = redact_output(output, secrets) + "\n" + redact_output(errors, secrets)
    lines = [line.strip() for line in combined.splitlines()
             if line.strip().strip("*│╵─ ") and not line.startswith("Warning: Permanently added")]
    important = [line for line in lines if ERROR_LINE.search(line)]
    return [line[:400] for line in list(dict.fromkeys(important or lines))[-3:]]


class CommandInterrupted(Failure):
    def __init__(self, message, output, errors):
        super().__init__(message)
        self.output = output
        self.errors = errors


def process(argv, timeout, data=None, stream=None, env=None):
    with subprocess.Popen(argv, stdin=stream or (subprocess.PIPE if data is not None else subprocess.DEVNULL),
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env) as child:
        deadline = time.monotonic() + timeout
        try:
            while True:
                check_running()
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise Failure("Command timed out")
                try:
                    output, errors = child.communicate(input=data, timeout=min(1, remaining))
                    return child.returncode, output, errors
                except subprocess.TimeoutExpired:
                    data = None
        except Failure as error:
            if child.poll() is None:
                child.kill()
            output, errors = child.communicate()
            raise CommandInterrupted(str(error), output, errors) from None
        finally:
            if child.poll() is None:
                child.kill()
                child.communicate()


class SSH:
    def __init__(self, run, key, deadline, target=None, stage=None, transcript=None):
        self.deadline = deadline
        self.logs = run / "logs"
        self.target = target
        self.stage = stage
        self.transcript = transcript
        self.command = ["ssh", "-F", "/dev/null", "-T", "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes",
                        "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3",
                        "-o", "StrictHostKeyChecking=accept-new", "-o", f"UserKnownHostsFile={run / 'known_hosts'}",
                        "-o", "GlobalKnownHostsFile=/dev/null", "-i", str(key)]
        self.env = dict(os.environ, TMPDIR=str(run), TMP=str(run), TEMP=str(run))

    def failure(self, host, label, reason, output, errors, secrets):
        lines = last_diagnostics(output, errors, secrets)
        target = self.target or host.plan.target.name
        stage = self.stage or re.sub(r"[^a-z0-9]+", "-", label.lower()).strip("-")
        self.logs.mkdir(mode=0o700, exist_ok=True)
        with (self.logs / f"{target}-{stage}.log").open("a", encoding="utf-8") as log:
            log.write("\n".join([f"[{label}] {reason}", *lines]) + "\n")
        suffix = " | ".join(lines)
        return Failure(f"{label}: {reason}" + (f": {suffix}" if suffix else ""))

    def run(self, host, label, script, data=None, stream=None, timeout=120,
            capture=False, sensitive=False, secrets=()):
        address = str(ipaddress.IPv4Address(host.public))
        output, errors = b"", b""
        reason = ""
        try:
            remaining = self.deadline - time.monotonic()
            if remaining <= 0:
                raise Failure("cloud run time limit reached")
            command = self.command + ["root@" + address, "bash -e -o pipefail -c " + shlex.quote(script)]
            code, output, errors = process(command, min(timeout, remaining), data=data, stream=stream, env=self.env)
            if code:
                reason = f"remote command failed (exit {code})"
        except CommandInterrupted as error:
            output, errors = error.output, error.errors
            reason = str(error)
        except Failure as error:
            reason = str(error)
        except OSError as error:
            reason = redact_output(error.strerror or type(error).__name__, secrets)
        if sensitive:
            if reason:
                diagnostics = "\n".join(SENSITIVE_ERROR.findall(redact_output(errors, secrets)))
                raise self.failure(host, label, reason, b"", diagnostics, ()) from None
            return output
        if capture and self.transcript is not None:
            event = {"step": label, "output": redact_output(output, secrets)}
            if reason and errors:
                event["diagnostics"] = last_diagnostics(b"", errors, secrets)
            self.transcript.append(event)
        if reason:
            raise self.failure(host, label, reason, output, errors, secrets) from None
        return output

    def put(self, host, name, content):
        self.run(host, "upload test script", "umask 077; cat > " + shlex.quote(WORK + "/" + name), data=content.encode())

    def wait(self, host):
        deadline = min(self.deadline, time.monotonic() + 240)
        while time.monotonic() < deadline:
            check_running()
            try:
                self.run(host, "SSH readiness", "install -d -m 0700 " + WORK, timeout=12)
                return
            except Failure:
                time.sleep(3)
        raise Failure(f"{host.plan.target.name}: SSH did not become ready")


def waited_machine(client, plan, server):
    for _ in range(75):
        check_running()
        try:
            host = client.machine(plan, server)
        except APIError as error:
            if error.status != 404:
                raise
            host = None
        if host:
            private = ipaddress.IPv4Address(host.private)
            public = ipaddress.IPv4Address(host.public)
            if private not in ipaddress.ip_network(SUBNET) or public == private:
                raise Failure(f"{plan.target.name}: unexpected VPC or public IP")
            return host
        time.sleep(3)
    raise Failure(f"{plan.target.name}: instance did not reach running state")


def host_tools(ssh, host):
    ssh.wait(host)
    ssh.run(host, "install test prerequisites", REMOTE_PREPARE, timeout=300)
    ssh.put(host, "checks.py", REMOTE_CHECKS)
    ssh.put(host, "range.py", RANGE_SERVER)


def host_java(ssh, host):
    ssh.put(host, "ReleaseJdbc.java", JAVA_PROBE)
    ssh.run(host, "install Java and compile JDBC probe", REMOTE_JAVA, timeout=300)


def serve(ssh, host, fallback=None):
    root = WORK + "/public"
    ip = str(ipaddress.IPv4Address(host.private))
    arguments = shlex.join([ip, root] + ([fallback] if fallback else []))
    ssh.run(host, "launch private Range server",
            REMOTE_TOOLS + f"""
install -d -m 0755 {root}
nohup python3 -B range.py {arguments} </dev/null >http.log 2>&1 &
for i in 1 2 3 4 5; do
    if curl -sS --max-time 2 http://{ip}:8086/ >/dev/null; then exit 0; fi
    sleep 1
done
exit 1
""")


def upload_site(ssh, node, archive):
    # The archive is streamed directly into the destination directory over one SSH session.
    with archive.open("rb") as stream:
        ssh.run(node, "upload release mirror", f"install -d {WORK}/public && tar -xf - -C {WORK}/public",
                stream=stream, timeout=1200)


def mirror_archive(site, run):
    archive = run / "mirror.tar"
    with tarfile.open(archive, "w") as output:
        for name in ("dist", "get", "manifest.json", "pkgs"):
            check_running()
            if (site / name).exists():
                output.add(site / name, arcname=name)
    return archive


def remote_checks(ssh, host, action, capture=False):
    return ssh.run(host, action, REMOTE_TOOLS + "python3 -B checks.py " + shlex.quote(action), capture=capture)


def stage_bootstrap(ssh, host, mirror, edition, user_agent):
    edition_arg = "--edition see" if edition == "see" else ""
    url = shlex.quote(mirror + "/get")
    script = REMOTE_TOOLS + f"""
curl -fsSL --retry 3 --user-agent {shlex.quote(user_agent)} {url} | bash -s cli --mirror {shlex.quote(mirror)}
cndbgo --version | grep -E 'cndbgo [0-9]+\.[0-9]+\.[0-9]+'
cndbgo list --json {edition_arg} | python3 -B checks.py catalog {host.plan.target.arch}
cndbgo list {edition_arg}
"""
    version = ssh.run(host, "bootstrap and catalog", script, timeout=300, capture=True).decode(errors="replace")
    return {"version": re.search(r"\bcndbgo [0-9]+\.[0-9]+\.[0-9]+", version)[0]}


def stage_install(ssh, host, license_data, edition):
    ssh.run(host, "stage the HighGo license",
            "install -d -m 0700 /opt/cndbgo/license/highgo && umask 077 && "
            "cat > /opt/cndbgo/license/highgo/license.dat", data=license_data, sensitive=True)
    extra = " --edition see" if edition == "see" else ""
    ssh.run(host, "install the four databases", REMOTE_TOOLS + "cndbgo install all" + extra + " 2>&1",
            timeout=2100, capture=True)
    ssh.run(host, "database status", REMOTE_TOOLS + "cndbgo status", capture=True)
    remote_checks(ssh, host, "installed", capture=True)
    return {"ports": PORTS, "highgo_edition": edition}


def stage_native(ssh, host, *dbs):
    ssh.run(host, "native SQL", "set -- " + shlex.join(dbs) + "\n" + NATIVE_SQL, timeout=180, capture=True)
    return {"databases": list(dbs)}


def stage_jdbc(ssh, host, probe):
    if probe.id == host.id or probe.plan.target.provider != host.plan.target.provider or probe.private == host.private:
        raise Failure("JDBC requires a distinct machine in the same cloud VPC")
    drivers = dict(line.split() for line in remote_checks(ssh, host, "drivers").decode().splitlines())
    results = {}
    for db in PORTS:
        try:
            get_credential = f"cat /opt/cndbgo/.state/{db}.credentials"
            raw = ssh.run(host, f"{db} credential retrieval", get_credential, sensitive=True)
            try:
                role_passwords = json.loads(raw)
                if not isinstance(role_passwords, dict):
                    raise ValueError
                user = {"dm8": "SYSDBA", "kingbase": "system", "vastbase": "vbadmin",
                        "highgo": "sysdba" if "sysdba" in role_passwords else "highgo"}[db]
                password = role_passwords[user]
                if not isinstance(password, str) or not re.fullmatch(r"[A-Za-z0-9_@#%+=,-]{12,47}", password):
                    raise ValueError
                wire = f"{user}\n{password}\n".encode()
            except (ValueError, KeyError, StopIteration):
                raise Failure(f"{db} administrator credential file is invalid") from None
            sm3 = db == "highgo" and user == "sysdba"
            native = drivers.get(db)
            if native and (not sm3 or native.startswith("com.highgo.")):
                driver = native
                location = f"http://{host.private}:8086/jdbc/{db}.jar"
            else:
                driver, artifact = HIGHGO_SM3_JAR if sm3 else FALLBACK_JARS[db]
                location = "https://maven.aliyun.com/repository/public/" + artifact
            certificate = None
            if sm3:
                certificate = WORK + f"/{host.plan.target.name}-highgo.crt"
                cert = ssh.run(host, "HighGo TLS certificate", "cat /data/cndbgo/highgo/server.crt")
                ssh.run(probe, "install HighGo TLS certificate", "umask 077; cat > " + shlex.quote(certificate),
                        data=cert)
            name = f"driver-{host.plan.target.name}-{db}.jar"
            url = jdbc_url(db, driver, host.private, certificate)
            cmd = ("curl -fsSL --retry 2 --max-time 90 -o " + shlex.quote(name) + " " + shlex.quote(location)
                   + "\nexec java -Djava.io.tmpdir=\"$TMPDIR\" -cp " + shlex.quote(".:" + name) + " ReleaseJdbc "
                   + shlex.join([driver, url, db]))
            reply = ssh.run(probe, f"{db} JDBC", REMOTE_TOOLS + cmd, data=wire, timeout=150,
                            capture=True, secrets=(password,))
            milliseconds, version, rejection = redact_output(reply, (password,)).splitlines()[-3:]
            if rejection != "Wrong password rejected":
                raise Failure(f"{db} JDBC did not confirm rejection of an invalid password")
            results[db] = {"status": "passed", "probe": probe.plan.target.name, "address": host.private,
                           "driver": driver, "database_version": version[:400], "milliseconds": int(milliseconds),
                           "wrong_password_rejected": True}
        except (Failure, ValueError, KeyError) as error:
            results[db] = {"status": "failed", "error": str(error) if isinstance(error, Failure) else "Invalid JDBC result"}
    return {"databases": results, "passed": all(item["status"] == "passed" for item in results.values())}


def stage_lifecycle(ssh, host):
    ssh.run(host, "status and stop all", REMOTE_TOOLS + "cndbgo status && cndbgo stop all", timeout=240, capture=True)
    remote_checks(ssh, host, "stopped", capture=True)
    ssh.run(host, "start all", REMOTE_TOOLS + "cndbgo start all", timeout=300, capture=True)
    remote_checks(ssh, host, "installed", capture=True)
    stage_native(ssh, host, *PORTS)
    ssh.run(host, "restart Kingbase", REMOTE_TOOLS + "cndbgo restart kingbase", timeout=180, capture=True)
    stage_native(ssh, host, "kingbase")
    ssh.run(host, "reset DM8", REMOTE_TOOLS + "cndbgo reset dm8", timeout=300, capture=True)
    stage_native(ssh, host, "dm8")
    return {"operations": ["status", "stop all", "start all", "restart kingbase", "reset dm8"]}


def stage_purge(ssh, host, install_attempted):
    script = REMOTE_TOOLS + f"expect_license={int(install_attempted)}\n" + r"""
if [[ -f /opt/cndbgo/license/highgo/license.dat ]]; then expect_license=1; fi
status=0
if command -v cndbgo >/dev/null; then
    cndbgo uninstall all --purge || status=$?
    cndbgo list || status=$?
else
    printf '%s\n' 'cndbgo CLI unavailable after bootstrap. Checking for database residue.'
fi
python3 -B checks.py purged "$expect_license" || status=$?
exit "$status"
"""
    output = ssh.run(host, "purge databases and check residue", script, timeout=300, capture=True)
    retained = b"HighGo license: retained" in output.splitlines()
    return {"highgo_license_retained": True if retained else None}


def matrix_for(targets):
    names = {target.name for target in TARGETS}
    requested = {target.strip() for target in targets.split(",")} if targets else names
    if not requested or requested - names:
        raise Failure("Unknown target. Use --list-targets to list the database test matrix.")
    selected = [target for target in TARGETS if target.name in requested]
    providers = {target.provider for target in selected}
    # A filtered Huawei run still needs a distinct peer to execute JDBC.
    planned = [target for target in TARGETS if target.name in requested
               or (target.provider == "huawei" and "huawei" in providers)]
    return selected, ([SEED] if "aliyun" in providers else []) + planned


def ssh_cidr(value):
    if not value:
        try:
            with urlopen("https://api.ipify.org", timeout=10) as response:
                value = response.read(80).decode().strip()
        except (OSError, UnicodeError):
            raise Failure("Could not find the SSH source IP. Supply --ssh-cidr.") from None
    try:
        network = ipaddress.IPv4Network(value)
    except ValueError:
        raise Failure("--ssh-cidr must be an IPv4 address or network") from None
    if network.prefixlen == 0:
        raise Failure("--ssh-cidr requires a restricted source network")
    return str(network)


def generate_key(run):
    key = run / "ssh-key"
    env = dict(os.environ, TMPDIR=str(run), TMP=str(run), TEMP=str(run))
    code, _, _ = process(["ssh-keygen", "-q", "-t", "rsa", "-b", "3072", "-N", "", "-f", str(key)],
                         30, env=env)
    if code:
        raise Failure("Could not generate ephemeral SSH key")
    return key, key.with_suffix(".pub").read_text().strip()


def budget_check(plans, limit, allow):
    half_hour = sum((plan.hourly for plan in plans), Decimal(0)) / 2
    if half_hour > limit and not allow:
        raise Failure(f"30-minute estimate CNY {half_hour} exceeds budget CNY {limit}")
    return half_hour


def launch(client, plan, plans, args, prefix, network, key):
    check_running()
    try:
        return client.launch(plan, prefix, network, key)
    except APIError as error:
        if not plan.spot or error.code not in STOCK_ERRORS:
            raise
    plan.spot = False
    plan.hourly = plan.on_demand
    budget_check(plans, args.max_budget_rmb, args.allow_over_budget)
    check_running()
    return client.launch(plan, prefix, network, key)


def run_matrix(args, plans, selected, clouds, archive, license_data, run, prefix, key, public_key, source, report):
    # Leave ten minutes for destruction before the earliest Alibaba auto-release.
    ssh = SSH(run, key, RUN_DEADLINE)
    user_agent = USER_AGENT
    transcript_dir = run / "transcripts"
    transcript_dir.mkdir(mode=0o700)
    transcripts = {target.name: {stage: {"status": "not_run"} for stage in ("host_info", *STAGES)}
                   for target in selected}
    for name, transcript in transcripts.items():
        write_json(transcript_dir / (name + ".json"), transcript)
    hosts, mirrors = {}, {}
    for name, cloud in clouds.items():
        group = [plan for plan in plans if plan.target.provider == name]
        primary = group[0]
        network = cloud.network(prefix, primary.zone, public_key, source)
        seed_id = launch(cloud, primary, plans, args, prefix, network, public_key)
        seed = waited_machine(cloud, primary, seed_id)
        host_tools(ssh, seed)
        hosts[primary.target.name] = seed
        if archive:
            upload_site(ssh, seed, archive)
        serve(ssh, seed, args.media_mirror if args.skip_media_upload else None)
        mirrors[name] = f"http://{seed.private}:8086" if archive else args.mirror
        for plan in group[1:]:
            server = launch(cloud, plan, plans, args, prefix, network, public_key)
            hosts[plan.target.name] = (plan, server)

    def prepare(pair):
        name, host = pair
        if isinstance(host, tuple):
            plan, server = host
            host = waited_machine(clouds[plan.target.provider], plan, server)
            host_tools(ssh, host)
            serve(ssh, host)
        if host.plan.target.seed or host.plan.target.provider == "huawei":
            host_java(ssh, host)
        return name, host

    def probe_for(target):
        if target.provider == "aliyun":
            return hosts[SEED.name]
        return next(host for name, host in hosts.items() if name != target.name
                    and host.plan.target.provider == "huawei")

    with ThreadPoolExecutor(max_workers=12) as pool:
        hosts = dict(pool.map(prepare, hosts.items()))
        results = {target.name: {} for target in selected}
        report["tests"] = results
        for phase in STAGES:
            check_running()

            def run_phase(target):
                name = target.name
                host = hosts[name]
                earlier = results[name]
                transcript = transcripts[name]
                if phase == "bootstrap":
                    events = []
                    info_ssh = SSH(run, key, RUN_DEADLINE, name, "host_info", events)
                    try:
                        info_ssh.run(host, "host information",
                                     "cat /etc/os-release\nuname -a\nlscpu | sed -n '1,15p'", capture=True)
                        transcript["host_info"] = {"status": "passed", "commands": events}
                    except Failure as error:
                        transcript["host_info"] = {"status": "failed", "error": str(error), "commands": events}
                    write_json(transcript_dir / (name + ".json"), transcript)
                events = []
                if phase in ("install", "native_sql", "jdbc", "lifecycle") and any(
                        entry.get("status") != "passed" for stage, entry in earlier.items()
                        if stage in ("bootstrap", "install")):
                    result = {"status": "skipped", "reason": "bootstrap or install failed"}
                else:
                    stage_ssh = SSH(run, key, RUN_DEADLINE, name, phase, events)
                    callbacks = {
                        "bootstrap": lambda: stage_bootstrap(
                            stage_ssh, host, mirrors[target.provider], args.highgo_edition, user_agent),
                        "install": lambda: stage_install(stage_ssh, host, license_data, args.highgo_edition),
                        "native_sql": lambda: stage_native(stage_ssh, host, *PORTS),
                        "jdbc": lambda: stage_jdbc(stage_ssh, host, probe_for(target)),
                        "lifecycle": lambda: stage_lifecycle(stage_ssh, host),
                        "purge": lambda: stage_purge(
                            stage_ssh, host, earlier.get("install", {}).get("status") in ("passed", "failed")),
                    }
                    start = time.monotonic()
                    try:
                        details = callbacks[phase]()
                        passed = details.pop("passed", True)
                        result = {"status": "passed" if passed else "failed", **details}
                    except Failure as error:
                        result = {"status": "failed", "error": str(error)}
                    result["seconds"] = round(time.monotonic() - start, 3)
                earlier[phase] = result
                transcript[phase] = {**result, "commands": events}
                write_json(transcript_dir / (name + ".json"), transcript)
                write_json(run / (name + ".json"), earlier)
                print(f"{name} {phase} {result['status']}", file=sys.stderr, flush=True)

            # All probes finish before any host can enter stop/start or purge.
            list(pool.map(run_phase, selected))
            write_json(run / "report.json", report)
    return all(stage["status"] == "passed" for result in results.values() for stage in result.values())


def mirror_url(value):
    parsed = urlsplit(value)
    if (parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username is not None
            or parsed.password is not None or parsed.query or parsed.fragment
            or any(character.isspace() or ord(character) < 32 for character in value)):
        raise argparse.ArgumentTypeError("Use an HTTP(S) mirror URL without credentials, query or fragment.")
    return value.rstrip("/")


def verify_mirror_speed_gate(args):
    if args.dry_run or args.cleanup_all or args.source_mirror:
        return
    mirror = args.media_mirror if args.skip_media_upload else args.mirror
    spec = importlib.util.spec_from_file_location("verify_download_speed", ROOT / "scripts/verify-download-speed.py")
    gate = importlib.util.module_from_spec(spec)
    try:
        spec.loader.exec_module(gate)
    except OSError:
        raise Failure("Could not load the mirror download gate") from None
    try:
        result = gate.verify(mirror=mirror, expected_cdn=args.expected_cdn, all_published=True,
                             min_mib_per_sec=args.min_mirror_mib_per_sec,
                             skip_benchmark=args.min_mirror_mib_per_sec == 0)
    except (gate.VerificationError, OSError, ValueError) as error:
        raise Failure(f"Mirror download gate failed: {error}") from None
    print(f"Mirror download gate passed ({len(result['objects'])} objects)")
    if "benchmark" in result:
        print(f"Mirror throughput {result['benchmark']['mib_per_sec']:.2f} MiB/s")


def arguments(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    operation = parser.add_mutually_exclusive_group()
    operation.add_argument("--dry-run", action="store_true", help="Query live stock, images and prices without creation")
    operation.add_argument("--list-targets", action="store_true", help="List supported targets and the automatic JDBC seed")
    operation.add_argument("--cleanup-all", action="store_true", help="Delete all matching test resources in both configured regions")
    parser.add_argument("--targets", metavar="NAME,NAME", help="Test selected hosts (adds the peer/seed for JDBC)")
    parser.add_argument("--aliyun-region", default="cn-hangzhou")
    parser.add_argument("--huawei-region", default="cn-east-3")
    parser.add_argument("--aliyun-csv", type=Path, default=os.getenv("CNDBGO_ALIYUN_CSV",
                        os.getenv("ALIYUN_CSV", str(BASE / "aliyun_accesskey.csv"))))
    parser.add_argument("--huawei-csv", type=Path, default=os.getenv("CNDBGO_HUAWEI_CSV",
                        os.getenv("HUAWEI_CSV", str(BASE / "huawei_credentials.csv"))))
    parser.add_argument("--highgo-license", type=Path,
                        default=os.getenv("CNDBGO_HIGHGO_LICENSE", str(BASE / "highgo-lic/license.dat")))
    parser.add_argument("--highgo-edition", choices=("enterprise", "see"), default="enterprise",
                        help="Use V9 enterprise (default) or exercise the V4.5 SM3 JDBC path")
    parser.add_argument("--source-mirror", type=mirror_url, help="Stage release media from this URL on the cloud seeds")
    parser.add_argument("--mirror", type=mirror_url, help=f"Use a complete public mirror directly (default: {DEFAULT_MIRROR})")
    parser.add_argument("--skip-media-upload", action="store_true", help="Upload the static CLI binaries and use public media redirects")
    parser.add_argument("--media-mirror", type=mirror_url, default=DEFAULT_MIRROR,
                        help="Public media source for --skip-media-upload")
    parser.add_argument("--min-mirror-mib-per-sec", type=float, default=1.0,
                        help="Minimum public mirror throughput in MiB/s (0 checks protocol only)")
    parser.add_argument("--expected-cdn", type=lambda value: mirror_url(value) if value else "",
                        help=f"Expected CDN (defaults to {DEFAULT_CDN} for {DEFAULT_MIRROR})")
    parser.add_argument("--ssh-cidr", help="Allow SSH only from this IPv4 CIDR (default: current public IPv4 /32)")
    parser.add_argument("--max-budget-rmb", default="5.0", metavar="CNY", help="30-minute budget (default: 5.0 CNY)")
    parser.add_argument("--allow-over-budget", action="store_true")
    args = parser.parse_args(argv)
    if not math.isfinite(args.min_mirror_mib_per_sec) or args.min_mirror_mib_per_sec < 0:
        parser.error("--min-mirror-mib-per-sec must be finite and nonnegative")
    if args.mirror and args.skip_media_upload:
        parser.error("--mirror and --skip-media-upload are alternative distribution modes")
    args.mirror = args.mirror or DEFAULT_MIRROR
    if args.expected_cdn is None:
        site = urlsplit(args.media_mirror if args.skip_media_upload else args.mirror)
        args.expected_cdn = DEFAULT_CDN if (site.scheme, site.hostname) == ("https", "cndbgo.cn") else ""
    for region in (args.aliyun_region, args.huawei_region):
        if not re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)+", region):
            parser.error("Invalid cloud region")
    args.max_budget_rmb = money(args.max_budget_rmb)
    return args


def print_quotes(plans, selected):
    selected_names = {target.name for target in selected}
    print(f"{'Target':25} {'Role':6} {'AZ':18} {'Flavor':20} {'Image':40} "
          f"{'Billing':9} {'CNY/hour':>10} {'On-demand CNY/h':>15}")
    for plan in plans:
        role = "test" if plan.target.name in selected_names else "probe"
        print(f"{plan.target.name:25} {role:6} {plan.zone:18} {plan.flavor:20} {plan.image:40} "
              f"{'spot' if plan.spot else 'on-demand':9} {plan.hourly:>10} {plan.on_demand:>15}")
    hourly = sum((plan.hourly for plan in plans), Decimal(0))
    print(f"30 min: CNY {hourly / 2:.4f}   60 min: CNY {hourly:.4f}   (excluding usage-based public egress)")
    return {"30_minutes_rmb": str(hourly / 2), "60_minutes_rmb": str(hourly),
            "includes_usage_based_public_egress": False}


@contextmanager
def stopping_on_signals():
    previous = {signum: signal.signal(signum, lambda *_: STOP.set()) for signum in (signal.SIGINT, signal.SIGTERM)}
    try:
        yield
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)


def cleanup_clouds(clouds, prefix, grace):
    def cleanup(pair):
        name, cloud = pair
        try:
            return name, destroy(cloud, prefix, grace=grace)
        except (Failure, KeyError, ValueError) as error:
            return name, {"remaining": None, "errors": [
                str(error) if isinstance(error, Failure) else "Cloud inventory response was invalid"]}
    with ThreadPoolExecutor(max_workers=2) as pool:
        return dict(pool.map(cleanup, clouds.items()))


def execute(args, run, run_id):
    global RUN_DEADLINE
    selected, matrix = matrix_for(args.targets)
    configurations = {"aliyun": (Alibaba, args.aliyun_region, args.aliyun_csv),
                      "huawei": (Huawei, args.huawei_region, args.huawei_csv)}
    providers = ("aliyun", "huawei") if args.cleanup_all else tuple(dict.fromkeys(target.provider for target in matrix))
    clouds = {}
    report = {"run_id": run_id, "cleanup": {}}
    prefix = PREFIX if args.cleanup_all else PREFIX + "-" + run_id
    launched = False
    key = run / "ssh-key"
    ok = False
    try:
        verify_mirror_speed_gate(args)
        for name in providers:
            constructor, region, csv_file = configurations[name]
            try:
                clouds[name] = constructor(region, credentials(csv_file))
            except Failure as error:
                if not args.cleanup_all:
                    raise
                report["cleanup"][name] = {"remaining": None, "errors": [str(error)]}
        if args.cleanup_all:
            ok = True
        else:
            plans = [plan for name, cloud in clouds.items()
                     for plan in cloud.plans([target for target in matrix if target.provider == name])]
            report.update(plan=[plan.json() for plan in plans], estimate=print_quotes(plans, selected))
            write_json(run / "report.json", report)
            if args.dry_run:
                ok = True
            else:
                budget_check(plans, args.max_budget_rmb, args.allow_over_budget)
                check_running()
                license_data = args.highgo_license.read_bytes()
                if not license_data:
                    raise Failure("The HighGo license file is empty")
                source = ssh_cidr(args.ssh_cidr)
                site = prepare_media(args, run, selected) if args.source_mirror or args.skip_media_upload else None
                archive = mirror_archive(site, run) if site else None
                key, public_key = generate_key(run)
                launched = True
                RUN_DEADLINE = time.monotonic() + RUN_LIMIT
                try:
                    ok = run_matrix(args, plans, selected, clouds, archive, license_data, run,
                                    prefix, key, public_key, source, report)
                finally:
                    report["plan"] = [plan.json() for plan in plans]
    except (Failure, OSError, ValueError, KeyError, IndexError) as error:
        report["error"] = str(error) if isinstance(error, Failure) else f"Run failed ({type(error).__name__})"
    finally:
        RUN_DEADLINE = None
        try:
            if launched or args.cleanup_all:
                report["cleanup"].update(cleanup_clouds(clouds, prefix, launched))
                ok = ok and not any(result["errors"] for result in report["cleanup"].values())
        finally:
            for file in (key, key.with_suffix(".pub"), run / "known_hosts", run / "known_hosts.old",
                         run / "mirror.tar"):
                file.unlink(missing_ok=True)
            mirror = run / "mirror"
            if mirror.is_dir():
                shutil.rmtree(mirror)
            report["passed"] = ok and not STOP.is_set()
            write_json(run / "report.json", report)
    if "error" in report:
        print(report["error"], file=sys.stderr)
    print(f"Report: {run / 'report.json'}")
    return 130 if STOP.is_set() else (0 if report["passed"] else 1)


def main(argv=None):
    try:
        args = arguments(argv)
        if args.list_targets:
            for target in (*TARGETS, SEED):
                print(f"{target.name:25} {target.provider:7} {target.arch:5} {target.cpu}C{target.gib}G"
                      + (" (automatic seed/JDBC probe)" if target.seed else ""))
            return 0
        if args.cleanup_all and args.targets:
            raise Failure("--cleanup-all scans both configured regions and does not accept --targets")
        matrix_for(args.targets)
        STOP.clear()
        run_id = utc().strftime("%y%m%d%H%M%S") + "-" + uuid.uuid4().hex[:8]
        base = BASE / "runs"
        if BASE.resolve() != BASE or base.resolve() != base:
            raise Failure("The release-test runs path must not be redirected by a symlink")
        os.umask(0o077)
        run = base / run_id
        run.mkdir(mode=0o700, parents=True)
        with stopping_on_signals():
            return execute(args, run, run_id)
    except (Failure, OSError) as error:
        print(str(error) if isinstance(error, Failure) else f"Could not access the run directory ({type(error).__name__})",
              file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
