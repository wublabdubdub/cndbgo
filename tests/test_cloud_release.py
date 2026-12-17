import ast
import contextlib
from datetime import datetime, timedelta, timezone
from decimal import Decimal
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from urllib.error import HTTPError
from urllib.parse import parse_qs

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/cloud-release-test.py"
SPEC = importlib.util.spec_from_file_location("cloud_release_test", SCRIPT)
release = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = release
SPEC.loader.exec_module(release)


def example_plan(target=release.SEED, spot=True):
    return release.Plan(target, "test-region", "test-az", "test-image", "ecs.e-c1m2.large",
                        "cloud_essd_entry", Decimal("1"), Decimal("4"), spot)


class MediaTests(unittest.TestCase):
    def test_prepare_media_stages_and_verifies_both_static_binaries(self):
        manifest = json.loads((SCRIPT.parent.parent / "server/www/manifest.json").read_text(encoding="utf-8"))
        for entry in manifest["packages"]:
            entry.update(size=1, sha256="a" * 64)
        args = SimpleNamespace(skip_media_upload=True, media_mirror="https://mirror.example", highgo_edition="enterprise")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            www = root / "server/www"
            dist = www / "dist"
            dist.mkdir(parents=True)
            (www / "get").write_text("fixture", encoding="utf-8")
            for name in release.RELEASE_BINARIES:
                binary = dist / name
                binary.write_bytes(name.encode())
                sidecar = dist / (name + ".sha256")
                sidecar.write_text(f"{hashlib.sha256(binary.read_bytes()).hexdigest()}  {name}\n", encoding="ascii")
            with patch.object(release, "ROOT", root), patch.object(release, "fetch_manifest", return_value=manifest):
                site = release.prepare_media(args, root / "valid", [release.SEED])
                checksums = json.loads((site / "manifest.json").read_text(encoding="utf-8"))
                self.assertEqual({item["engine"] for item in checksums["packages"] if item["sha256"]},
                                 set(release.PORTS))
                self.assertEqual(sorted(path.name for path in (site / "dist").iterdir()),
                                 sorted([name + ext for name in release.RELEASE_BINARIES for ext in ("", ".sha256")]))
                (dist / release.RELEASE_BINARIES[-1]).write_bytes(b"bad")
                with self.assertRaisesRegex(release.Failure, "Local release binary checksum mismatch"):
                    release.prepare_media(args, root / "invalid", [release.SEED])


class SigningTests(unittest.TestCase):
    def test_aliyun_rpc_signature(self):
        params = {"RegionId": "cn-hangzhou", "Name": "a b*", "Action": "DescribeInstances",
                  "AccessKeyId": "test-id"}
        self.assertEqual(release.query_string(params),
                         "AccessKeyId=test-id&Action=DescribeInstances&Name=a%20b%2A&RegionId=cn-hangzhou")
        self.assertEqual(release.aliyun_sign(params, "sample-secret"), "TvafSKJfORdO8CF3tIFdPV6Vs9k=")

    def test_huawei_signs_sorted_query_and_trailing_slash(self):
        headers = release.huawei_sign("GET", "ims.cn-east-3.myhuaweicloud.com", "/v2/cloudimages",
                                      "limit=2&name=kylin%20v10", b"", "test-id", "sample-secret",
                                      "20261216T010203Z")
        self.assertEqual(headers["Authorization"],
                         "SDK-HMAC-SHA256 Access=test-id, SignedHeaders=content-type;host;x-sdk-date, "
                         "Signature=318effa89eca129b0a0cac6c71796afa75add6d9fb32716c6a3016f109f95126")

    def test_rpc_retries_refresh_signature_and_never_reports_response_message(self):
        cloud = release.Alibaba("cn-hangzhou", ("id", "sample-secret"))
        requests = []

        def respond(request, timeout):
            requests.append(parse_qs(request.data.decode()))
            if len(requests) == 1:
                raise HTTPError(request.full_url, 429, "throttle", {}, io.BytesIO(b'{"Code":"Throttling"}'))
            raise HTTPError(request.full_url, 403, "denied", {},
                            io.BytesIO(b'{"Code":"Forbidden","Message":"sample-secret"}'))

        with patch.object(release.API_OPENER, "open", side_effect=respond), patch.object(release.time, "sleep"):
            with self.assertRaisesRegex(release.APIError, r"HTTP 403 \(Forbidden\)$"):
                cloud.rpc("DescribeVpcs", "vpc")
        self.assertEqual([req["Version"] for req in requests], [["2016-04-28"]] * 2)
        self.assertNotEqual(requests[0]["SignatureNonce"], requests[1]["SignatureNonce"])
        self.assertNotEqual(requests[0]["Signature"], requests[1]["Signature"])
        self.assertNotIn("sample-secret", str(requests))

    def test_csv_normalization_and_rejects_ambiguous_records(self):
        with tempfile.TemporaryDirectory() as directory:
            csv = Path(directory) / "sample.csv"
            csv.write_text("\ufeffUser Name,Access Key Id,Secret Access Key\naccount,example-id,example-secret\n")
            self.assertEqual(release.credentials(csv), ("example-id", "example-secret"))
            with csv.open("a") as stream:
                stream.write("second,id2,secret2\n")
            with self.assertRaises(release.Failure) as error:
                release.credentials(csv)
            self.assertNotIn("example-secret", str(error.exception))


class CloudTests(unittest.TestCase):
    def test_highgo_license_default_and_overrides(self):
        base = Path("release-test-workspace")
        with patch.object(release, "BASE", base), patch.dict(os.environ, clear=True):
            self.assertEqual(release.arguments([]).highgo_license, base / "highgo-lic/license.dat")
            os.environ["CNDBGO_HIGHGO_LICENSE"] = "custom-license.dat"
            self.assertEqual(release.arguments([]).highgo_license, Path("custom-license.dat"))
            self.assertEqual(release.arguments(["--highgo-license", "explicit.dat"]).highgo_license,
                             Path("explicit.dat"))

    def test_matrix_and_filter_add_the_required_independent_probe(self):
        selected, plans = release.matrix_for(None)
        self.assertEqual(len(selected), 11)
        self.assertEqual(len(plans), 12)
        self.assertEqual(sum(target.provider == "aliyun" for target in selected), 9)
        self.assertEqual(release.matrix_for("ubuntu22-arm64")[1][0], release.SEED)
        selected, plans = release.matrix_for("kylin10-arm64")
        self.assertEqual([target.name for target in selected], ["kylin10-arm64"])
        self.assertEqual([target.name for target in plans], ["kylin10-amd64", "kylin10-arm64"])
        with self.assertRaises(release.Failure):
            release.matrix_for("invalid-machine")

    def test_aliyun_inventory_pagination(self):
        cloud = release.Alibaba("cn-hangzhou", ("id", "secret"))
        with patch.object(cloud, "rpc", side_effect=[
            {"Instances": {"Instance": [{"InstanceId": "i-first"}]}, "TotalCount": 51},
            {"Instances": {"Instance": [{"InstanceId": "i-second"}]}, "TotalCount": 51},
        ]) as rpc:
            items = list(cloud.pages("DescribeInstances", "Instances.Instance"))
        self.assertEqual([item["InstanceId"] for item in items], ["i-first", "i-second"])
        self.assertEqual([call.kwargs["PageNumber"] for call in rpc.call_args_list], [1, 2])

    def test_aliyun_create_payload_and_fallback_budget(self):
        cloud = release.Alibaba("cn-hangzhou", ("id", "secret"))
        plan = example_plan()
        clock = datetime(2026, 12, 16, 1, 2, 3, tzinfo=timezone.utc)
        with patch.object(release, "utc", return_value=clock), patch.object(
                cloud, "rpc", return_value={"InstanceIdSets": {"InstanceIdSet": ["i-demo"]}}) as rpc:
            self.assertEqual(cloud.launch(plan, "test-run", ("subnet", "sg"), "public-key"), "i-demo")
        payload = rpc.call_args.kwargs
        self.assertEqual(payload["InstanceChargeType"], "PostPaid")
        self.assertEqual(payload["SpotStrategy"], "SpotAsPriceGo")
        self.assertEqual(payload["InternetChargeType"], "PayByTraffic")
        self.assertEqual(payload["SystemDisk.Category"], "cloud_essd_entry")
        self.assertEqual(datetime.strptime(payload["AutoReleaseTime"], "%Y-%m-%dT%H:%M:%SZ"),
                         (clock + timedelta(hours=1)).replace(tzinfo=None))
        with patch.object(cloud, "launch", side_effect=release.APIError("stock", 400, "OperationDenied.NoStock")) as launch:
            args = SimpleNamespace(max_budget_rmb=Decimal("1"), allow_over_budget=False)
            with self.assertRaisesRegex(release.Failure, "exceeds budget"):
                release.launch(cloud, plan, [plan], args, "release", ("subnet", "sg"), "public-key")
        self.assertFalse(plan.spot)
        launch.assert_called_once()

    def test_huawei_project_marker_and_async_volume_eip_delete(self):
        with patch.object(release.Huawei, "request", return_value={
                "projects": [{"name": "cn-east-3", "id": "east"}, {"name": "cn-north-4", "id": "north"}],
        }) as request:
            cloud = release.Huawei("cn-east-3", ("id", "secret"))
        request.assert_called_once_with("iam", "GET", "/v3/auth/projects")
        self.assertEqual(cloud.project, "east")
        with patch.object(cloud, "request", side_effect=[
                {"images": [{"id": "a"}], "page_info": {"next_marker": "a"}},
                {"images": [{"id": "b"}]}]) as request:
            self.assertEqual([image["id"] for image in cloud.pages("ims", "/v2/cloudimages", "images")],
                             ["a", "b"])
        self.assertEqual(request.call_args.args[3]["marker"], "a")
        with patch.object(cloud, "request", return_value={"job_id": "job"}) as request, \
                patch.object(cloud, "job") as job:
            cloud.delete("instances", "ecs")
        self.assertEqual(request.call_args.kwargs["body"],
                         {"servers": [{"id": "ecs"}], "delete_publicip": True, "delete_volume": True})
        job.assert_called_once_with("job")

    def test_huawei_prefers_free_kylin_sp3_images_and_a_shared_az(self):
        with patch.object(release.Huawei, "request", return_value={
                "projects": [{"name": "cn-east-3", "id": "east"}],
        }):
            cloud = release.Huawei("cn-east-3", ("id", "secret"))

        def image(ident, name, **fields):
            return {"id": ident, "name": name, "__platform": "KylinOS", "updated_at": "2026-01-01",
                    "__os_version": "KylinOS V10 SP3 64bit", **fields}

        market = [
            image("amd64-sp3", "V10_SP3_2403_X86_CDSQ_R", is_charge="false"),
            image("arm64-sp3", "V10_SP3_2403_ARM_CDSQ_R", is_charge="FALSE", __support_arm="true"),
            image("zz-paid", "V10_SP3_X86", is_charge="true"),
            image("zz-unpriced", "V10_SP3_ARM"),
            image("zz-unknown-charge", "V10_SP3_X86", is_charge="unknown"),
            *(image("zz-app-" + name, "V10_SP3_X86_" + name, is_charge="false")
              for name in ("aTrust", "vAF", "安全网关", "数据网关", "软件服务器", "desktop")),
        ]
        gold = [
            {**image("gold-kunpeng", "Kylin Linux Advanced Server for Kunpeng V10", __support_arm="true",
                     __productcode=""), "__os_version": "KylinOS V10 64bit", "updated_at": "2026-12-15"},
        ]
        inventory = {"cn-east-3a": ("s7n.xlarge.2", "kc2.xlarge.2"), "cn-east-3b": ("s7n.xlarge.2",),
                     "cn-east-3c": ("kc2.xlarge.2",)}

        def request(service, method, path, params=None, **kwargs):
            if path.endswith("/os-availability-zone"):
                return {"availabilityZoneInfo": [{"zoneName": zone, "zoneState": {"available": True}}
                                                 for zone in inventory]}
            if path.endswith("/flavors"):
                return {"flavors": [{"id": spec, "vcpus": "4", "ram": 8192}
                                    for spec in inventory[params["availability_zone"]]]}
            if path == "/v2/cloudimages":
                self.assertEqual(params, {"__imagetype": params["__imagetype"], "__platform": "KylinOS",
                                          "status": "active", "limit": 100})
                return {"images": {"market": market, "gold": gold}[params["__imagetype"]]}
            if path.endswith("/publicips"):
                return {"publicip": {"id": "eip", "public_ip_address": "192.0.2.1"}}
            if path.endswith("/cloudservers"):
                return {"serverIds": ["server"]}
            self.fail(f"Unexpected Huawei request to {service} {method} {path}")

        with patch.object(cloud, "request", side_effect=request) as api, patch.object(
                cloud, "rate", side_effect=lambda spec, zone: Decimal("2" if zone == "cn-east-3a" else "1")):
            plans = cloud.plans(release.TARGETS[:2])
            self.assertEqual([(plan.image, plan.flavor, plan.zone) for plan in plans], [
                ("amd64-sp3", "s7n.xlarge.2", "cn-east-3a"),
                ("arm64-sp3", "kc2.xlarge.2", "cn-east-3a"),
            ])
            calls = [call for call in api.call_args_list if call.args[2] == "/v2/cloudimages"]
            self.assertCountEqual([call.args[3]["__imagetype"] for call in calls], ["gold", "market"])
            for plan in plans:
                cloud.launch(plan, "test-run", ("vpc", "subnet", "sg"), "public-key")
                server = api.call_args.kwargs["body"]["server"]
                self.assertEqual((server["availability_zone"], server["imageRef"]), ("cn-east-3a", plan.image))

            market.pop(1)
            del inventory["cn-east-3a"]
            plans = cloud.plans(release.TARGETS[:2])
            self.assertEqual([(plan.image, plan.zone) for plan in plans], [
                ("amd64-sp3", "cn-east-3b"), ("gold-kunpeng", "cn-east-3c"),
            ])

    def test_huawei_classifies_arm_by_name_or_support_flag(self):
        for name, flag in (("Kylin V10 ARM", ""), ("Kylin V10 Kunpeng", "false"),
                           ("Kylin V10 aarch64", ""), ("Kylin V10", "TRUE")):
            with self.subTest(name=name, flag=flag):
                images = [{"id": "arm", "name": name, "__support_arm": flag}]
                self.assertEqual(release.choose_kylin_image(images, "arm64"), "arm")
                self.assertIsNone(release.choose_kylin_image(images, "amd64"))

    def test_cleanup_rechecks_inventory_and_filters_ownership(self):
        cloud = Mock(name="cloud")
        cloud.name = "aliyun"
        resources = {"instances": ["i1"], "groups": ["sg1"], "subnets": ["sub1"], "vpcs": ["vpc1"]}
        cloud.resources.side_effect = lambda kind, prefix: resources[kind][:]
        cloud.delete.side_effect = lambda kind, resource: resources[kind].remove(resource)
        report = release.destroy(cloud, release.PREFIX + "-other", pause=lambda _: None)
        self.assertEqual(report, {"remaining": {kind: 0 for kind in resources}, "errors": []})
        self.assertEqual(cloud.resources.call_count, 12)
        self.assertTrue(release.is_owned({"name": release.PREFIX + "-other-host"}, release.PREFIX + "-other"))
        self.assertFalse(release.is_owned({"name": release.PREFIX + "-other2-host"}, release.PREFIX + "-other"))
        self.assertTrue(release.is_owned({"name": "renamed", "tags": {release.PREFIX + "=test"}}, release.PREFIX))

    def test_dry_run_calls_live_planning_interface_without_writes_to_cloud(self):
        aliyun, huawei = Mock(), Mock()
        aliyun.plans.side_effect = lambda targets: [example_plan(target) for target in targets]
        huawei.plans.side_effect = lambda targets: [example_plan(target, spot=False) for target in targets]
        args = release.arguments(["--dry-run"])
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()) as output, \
                patch.object(release, "credentials", return_value=("placeholder", "placeholder")), \
                patch.object(release, "Alibaba", return_value=aliyun), \
                patch.object(release, "Huawei", return_value=huawei):
            self.assertEqual(release.execute(args, Path(directory), "test"), 0)
            report = json.loads((Path(directory) / "report.json").read_text())
        self.assertIn("30 min", output.getvalue())
        self.assertEqual(len(report["plan"]), 12)
        self.assertEqual(report["cleanup"], {})
        for cloud in (aliyun, huawei):
            self.assertEqual([entry[0] for entry in cloud.method_calls], ["plans"])

    def test_release_uses_public_mirror_unless_staging_is_requested(self):
        for flags, expected, staged in (
                ([], "https://cndbgo.cn", False),
                (["--mirror", "https://mirror.example/"], "https://mirror.example", False),
                (["--source-mirror", "http://media.example:8086/"], "https://cndbgo.cn", True),
                (["--skip-media-upload"], "https://cndbgo.cn", True)):
            with self.subTest(flags=flags), tempfile.TemporaryDirectory() as directory, contextlib.ExitStack() as stack:
                run = Path(directory)
                args = release.arguments(["--targets", "centos7-amd64", *flags])
                args.highgo_license = run / "test-license"
                args.highgo_license.write_bytes(b"fixture license")
                seed = run / "mirror"
                archive = run / "mirror.tar"
                cloud = Mock()
                cloud.plans.side_effect = lambda targets: [example_plan(target) for target in targets]
                stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
                stack.enter_context(patch.object(release, "credentials", return_value=("placeholder", "placeholder")))
                stack.enter_context(patch.object(release, "Alibaba", return_value=cloud))
                stack.enter_context(patch.object(release, "ssh_cidr", return_value="192.0.2.1/32"))
                stack.enter_context(patch.object(release, "generate_key", return_value=(run / "ssh-key", "public-key")))
                stack.enter_context(patch.object(release, "cleanup_clouds", return_value={}))
                gate = stack.enter_context(patch.object(release, "verify_mirror_speed_gate"))
                prepare = stack.enter_context(patch.object(release, "prepare_media", return_value=seed))
                package = stack.enter_context(patch.object(release, "mirror_archive", return_value=archive))
                run_matrix = stack.enter_context(patch.object(release, "run_matrix", return_value=True))

                self.assertEqual(release.execute(args, run, "test"), 0)
                gate.assert_called_once_with(args)
                self.assertEqual(args.mirror, expected)
                self.assertEqual(args.media_mirror, "https://cndbgo.cn")
                self.assertEqual(args.min_mirror_mib_per_sec, 1.0)
                self.assertEqual(run_matrix.call_args.args[4], archive if staged else None)
                if staged:
                    prepare.assert_called_once()
                    package.assert_called_once_with(seed, run)
                else:
                    prepare.assert_not_called()
                    package.assert_not_called()
                if "--source-mirror" in flags:
                    self.assertEqual(prepare.call_args.args[0].source_mirror, "http://media.example:8086")


class ProbeTests(unittest.TestCase):
    def test_range_handler_get_head_resume_and_unsatisfiable(self):
        namespace = {}
        exec(release.RANGE_SERVER.split("\nos.chdir", 1)[0], namespace)
        handler = namespace["Handler"].__new__(namespace["Handler"])
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "data"
            path.write_bytes(b"abcdefgh")
            handler.path = "/data"
            handler.translate_path = Mock(return_value=str(path))
            handler.send_response = Mock()
            handler.send_header = Mock()
            handler.end_headers = Mock()
            with patch.object(Path, "cwd", return_value=path.parent):
                for value, status, body in ((None, 200, b"abcdefgh"), ("bytes=2-", 206, b"cdefgh"),
                                            ("bytes=2-3", 206, b"cd"), ("bytes=-2", 206, b"gh"),
                                            ("bytes=8-", 416, b"")):
                    with self.subTest(value=value):
                        handler.command = "GET"
                        handler.headers = {"Range": value} if value else {}
                        output = io.BytesIO()
                        stream = handler.send_head()
                        if stream:
                            with stream:
                                handler.copyfile(stream, output)
                        self.assertEqual(output.getvalue(), body)
                        handler.send_response.assert_called_with(status)
                        handler.send_header.assert_any_call("Content-Length", str(len(body)))
                handler.command = "HEAD"
                handler.headers = {"Range": "bytes=1-2"}
                handler.wfile = io.BytesIO()
                handler.do_HEAD()
                self.assertEqual(handler.wfile.getvalue(), b"")
                handler.send_response.assert_called_with(206)

    def test_jdbc_stdin_and_private_endpoint(self):
        probe = release.Machine(example_plan(), "probe", "172.26.1.3", "192.0.2.3")
        host = release.Machine(example_plan(release.TARGETS[-1]), "server", "172.26.1.4", "192.0.2.4")
        ssh = Mock()
        fallbacks = {
            "dm8": ("dm.jdbc.driver.DmDriver", "com/dameng/DmJdbcDriver18/8.1.3.140/DmJdbcDriver18-8.1.3.140.jar"),
            "kingbase": ("com.kingbase8.Driver", "cn/com/kingbase/kingbase8/9.0.1/kingbase8-9.0.1.jar"),
            "vastbase": ("org.opengauss.Driver", "org/opengauss/opengauss-jdbc/5.0.0/opengauss-jdbc-5.0.0.jar"),
            "highgo": ("org.postgresql.Driver", "org/postgresql/postgresql/42.7.8/postgresql-42.7.8.jar"),
        }
        bundled = {db: driver for db, (driver, _) in fallbacks.items()}
        bundled["highgo"] = "com.highgo.jdbc.Driver"

        def run(machine, label, script, **parts):
            if label == "drivers":
                return "\n".join(f"{db} {driver}" for db, driver in installed.items()).encode()
            if "credential" in label:
                db = label.split()[0]
                role = dict(zip(release.PORTS, ("SYSDBA", "system", "vbadmin", "highgo")))[db]
                credentials = {role: "Example_Secret123"}
                if db == "vastbase":
                    credentials["cndbgovb"] = "Example_Secret123"
                return json.dumps(credentials).encode()
            observed[label.split()[0]] = (machine, script, parts["data"])
            return b"10\nVersion 1\nWrong password rejected\n"

        ssh.run.side_effect = run
        for installed in ({}, bundled):
            with self.subTest(bundled=bool(installed)):
                observed = {}
                results = release.stage_jdbc(ssh, host, probe)
                self.assertTrue(results["passed"])
                self.assertEqual(set(observed), set(fallbacks))
                for db, (machine, command, data) in observed.items():
                    driver, artifact = fallbacks[db]
                    self.assertEqual(machine, probe)
                    self.assertIn(f"172.26.1.4:{release.PORTS[db]}", command)
                    self.assertNotIn("192.0.2.4", command)
                    self.assertNotIn("Example_Secret123", command)
                    self.assertTrue(data.endswith(b"Example_Secret123\n"))
                    if db == "vastbase":
                        self.assertTrue(data.startswith(b"vbadmin\n"))
                    jdbc = results["databases"][db]
                    self.assertTrue(jdbc["wrong_password_rejected"])
                    self.assertEqual(jdbc["driver"], installed.get(db, driver))
                    if installed:
                        self.assertIn(f"http://172.26.1.4:8086/jdbc/{db}.jar", command)
                        self.assertNotIn("maven.aliyun.com", command)
                    else:
                        self.assertIn(f"https://maven.aliyun.com/repository/public/{artifact}", command)
                self.assertNotIn("Example_Secret123", str(results))
        with self.assertRaises(release.Failure):
            release.stage_jdbc(ssh, host, host)

    def test_native_sql_connects_disql_before_running_and_prints_compact_results(self):
        fixture = r"""
disql() {
    [[ $# == 1 && $1 == /nolog ]] || return 11
    IFS= read -r connect
    IFS= read -r whenever
    IFS= read -r lineshow
    [[ $connect == 'CONNECT / AS SYSDBA' ]] || return 12
    [[ $whenever == 'WHENEVER SQLERROR EXIT SQL.SQLCODE' ]] || return 13
    [[ $lineshow == 'SET LINESHOW OFF' ]] || return 14
    sql_input=$(cat)
    [[ $sql_input == *'CREATE TABLE '* && $sql_input == *'VALUES (741035);'* &&
       $sql_input == *'SELECT id FROM '* && $sql_input == *'DROP TABLE '* &&
       $sql_input == *EXIT ]] || return 15
    printf 'DIsql banner\n  741035  \n'
}
pg_fixture() {
    [[ "$*" == "-X -v ON_ERROR_STOP=1 -At" ]] || return 16
    sql_input=$(cat)
    [[ $sql_input == *'SELECT id FROM '* ]] || return 17
    printf '741035\n'
}
ksql() { pg_fixture "$@"; }
vsql() { printf 'root vsql\n' >&2; pg_fixture "$@"; }
psql() { pg_fixture "$@"; }
su() {
    [[ $# == 4 && $1 == - && $2 == cndbgovb && $3 == -c && $4 == 'vsql -X -v ON_ERROR_STOP=1 -At' ]] || return 18
    IFS= read -r sql_input
    [[ $sql_input == 'SELECT 741035;' ]] || return 19
    printf 'cndbgovb vsql\n' >&2
    printf '741035\n'
}
"""
        native = release.NATIVE_SQL.removeprefix(release.REMOTE_TOOLS)
        result = subprocess.run(["bash", "-e", "-o", "pipefail", "-c", fixture + native, "bash", *release.PORTS],
                                text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines(), [f"[{db}] SELECT 741035 OK" for db in release.PORTS])
        self.assertEqual(result.stderr.splitlines(), ["root vsql", "cndbgovb vsql"])

    def test_javac_targets_java_eight_even_when_compiler_is_newer(self):
        fixture = "javac() { printf '%s\\n' \"$*\"; }\n"
        script = fixture + release.REMOTE_JAVA.removeprefix(release.REMOTE_TOOLS)
        result = subprocess.run(["bash", "-e", "-c", script], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), "-encoding UTF-8 -source 8 -target 8 ReleaseJdbc.java")

    def test_ssh_keeps_three_diagnostics_and_redacts_snapshot_and_error(self):
        host = release.Machine(example_plan(release.TARGETS[-1]), "server", "172.26.1.4", "192.0.2.4")
        with tempfile.TemporaryDirectory() as directory:
            run = Path(directory)
            events = []
            ssh = release.SSH(run, run / "ssh-key", time.monotonic() + 60, host.plan.target.name, "install", events)
            output = (b'  |  password   \x1b[31mFixture\x1b[0mSecret123#\n'
                      b'{"SYSDBA": "plain-test-value"}\n'
                      b'ERROR: first error\nERROR: curl returned HTTP 403\n')
            errors = (b"curl: (22) The requested URL returned error: 403\n"
                      b"kingbase HBA policy failed: ExampleUnlabelled123#\n"
                      b"100.0% 2.2 GiB\n")
            with patch.object(release, "process", return_value=(22, output, errors)):
                with self.assertRaises(release.Failure) as failure:
                    ssh.run(host, "install databases", "remote command", capture=True)
            log = (run / "logs/centos7-amd64-install.log").read_text()
            self.assertEqual(log.splitlines()[1:], [
                "ERROR: curl returned HTTP 403",
                "curl: (22) The requested URL returned error: 403",
                "kingbase HBA policy failed: ***",
            ])
            self.assertIn("curl: (22)", str(failure.exception))
            self.assertIn("kingbase HBA policy failed: ***", str(failure.exception))
            self.assertIn("***", events[0]["output"])
            saved = log + str(failure.exception) + str(events)
            for secret in ("FixtureSecret123#", "plain-test-value", "ExampleUnlabelled123#", "\x1b"):
                self.assertNotIn(secret, saved)

    def test_ssh_captures_partial_timeout_diagnostics_but_omits_raw_credentials(self):
        host = release.Machine(example_plan(), "server", "172.26.1.4", "192.0.2.4")
        with tempfile.TemporaryDirectory() as directory:
            run = Path(directory)
            ssh = release.SSH(run, run / "ssh-key", time.monotonic() + 60, stage="jdbc")
            with patch.object(release, "process", side_effect=release.CommandInterrupted(
                    "Command timed out", b"", b"SQLState 28P01 exact-secret-test\n")):
                with self.assertRaisesRegex(release.Failure, r"Command timed out.*SQLState 28P01 \*\*\*"):
                    ssh.run(host, "DM8 JDBC", "ignored", secrets=("exact-secret-test",))
            with patch.object(release, "process", return_value=(1, b"unlabelled-private-text", b"raw-credential-file")):
                with self.assertRaisesRegex(release.Failure, r"remote command failed \(exit 1\)$"):
                    ssh.run(host, "credential retrieval", "ignored", capture=True, sensitive=True)
            saved = (run / "logs/aliyun-seed-jdbc-jdbc.log").read_text()
            for secret in ("exact-secret-test", "unlabelled-private-text", "raw-credential-file"):
                self.assertNotIn(secret, saved)

    def test_purge_only_requires_license_after_install_or_if_already_present(self):
        host = release.Machine(example_plan(), "server", "172.26.1.4", "192.0.2.4")
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "license.dat"
            ssh = Mock()

            def run(machine, label, script, **kwargs):
                script = script.replace("/opt/cndbgo/license/highgo/license.dat", shlex.quote(str(path)))
                prelude = (
                    "cndbgo() { printf 'cndbgo %s\\n' \"$*\"; }\n"
                    "python3() {\n"
                    f"    if [[ -f {shlex.quote(str(path))} ]]; then echo 'HighGo license: retained'; "
                    "elif [[ \"$4\" == 1 ]]; then echo 'License did not survive purge' >&2; return 1; "
                    "else echo 'HighGo license: not staged'; fi\n"
                    "}\n"
                )
                result = subprocess.run(["bash", "-e", "-o", "pipefail", "-c", prelude + script],
                                        capture_output=True)
                if result.returncode:
                    raise release.Failure(result.stderr.decode().strip())
                return result.stdout

            ssh.run.side_effect = run
            with patch.object(release, "REMOTE_TOOLS", ""):
                self.assertIsNone(release.stage_purge(ssh, host, False)["highgo_license_retained"])
                with self.assertRaisesRegex(release.Failure, "License did not survive purge"):
                    release.stage_purge(ssh, host, True)
                path.touch()
                self.assertTrue(release.stage_purge(ssh, host, False)["highgo_license_retained"])
                ssh.run.assert_called_with(host, "purge databases and check residue", unittest.mock.ANY,
                                           timeout=300, capture=True)

    def test_matrix_records_each_phase_and_bootstrap_failure_still_purges(self):
        selected, targets = release.matrix_for("centos7-amd64")
        plans = [example_plan(target) for target in targets]
        cloud = Mock()
        args = release.arguments(["--targets", selected[0].name])

        def machine(client, plan, server):
            return release.Machine(plan, server, "172.26.1.4" if plan.target.seed else "172.26.1.5", "192.0.2.4")

        for broken_bootstrap in (False, True):
            with self.subTest(broken_bootstrap=broken_bootstrap), tempfile.TemporaryDirectory() as directory, \
                    contextlib.ExitStack() as stack:
                run = Path(directory)
                output_for = {
                    "cat /etc/os-release": b"ID=centos\nArchitecture: x86_64\n",
                    "curl -fsSL": b"cndbgo 0.2.0\nENGINE DATABASE VERSION\n",
                    "cndbgo install all": ("拉取介质 100.0%\n✓ 安装完成，数据库访问信息\n" + "\n".join(
                        f"● {db} 运行中\n  │  密码   InstallFixture{index}#"
                        for index, db in enumerate(release.PORTS))).encode(),
                    "cndbgo status": b"database status\n  |  password   FixturePassword123#\n",
                    "checks.py installed": b"kingbase: IPv4 and IPv6 use scram-sha-256\n",
                    "run_sql()": b"[dm8] SELECT 741035 OK\n",
                    "cndbgo uninstall": b"ENGINE DATABASE VERSION\nNo residue\n",
                }
                timeouts = []
                purge_scripts = []

                def process(argv, timeout, **kwargs):
                    script = shlex.split(argv[-1])[-1]
                    if "cndbgo install all" in script:
                        timeouts.append(timeout)
                        self.assertIn("cndbgo install all 2>&1", script)
                    if "uninstall all" in script:
                        purge_scripts.append(script)
                    if broken_bootstrap and "curl -fsSL" in script:
                        return 22, b"", b"curl: (22) The requested URL returned error: 403\n"
                    output = b"".join(value for key, value in output_for.items() if key in script)
                    return 0, output, b""

                stack.enter_context(patch.object(release, "RUN_DEADLINE", time.monotonic() + 3000))
                stack.enter_context(patch.object(release, "waited_machine", side_effect=machine))
                stack.enter_context(patch.object(release, "launch", side_effect=["seed", "db"]))
                stack.enter_context(patch.object(release, "process", side_effect=process))
                stack.enter_context(patch.object(release, "stage_jdbc", return_value={
                    "databases": {"kingbase": {"driver": "com.kingbase8.Driver", "wrong_password_rejected": True}},
                    "passed": True,
                }))
                for step in ("host_tools", "host_java", "serve"):
                    stack.enter_context(patch.object(release, step))

                report = {}
                self.assertEqual(release.run_matrix(args, plans, selected, {"aliyun": cloud}, None,
                                                    b"license fixture", run, "test", run / "key",
                                                    "public-key", "192.0.2.1/32", report), not broken_bootstrap)
                snapshot = (run / "transcripts/centos7-amd64.json").read_text()
                self.assertNotIn("FixturePassword123#", snapshot)
                self.assertNotIn("InstallFixture", snapshot)
                data = json.loads(snapshot)
                self.assertEqual(set(data), {"host_info", *release.STAGES})
                self.assertIn("ID=centos", data["host_info"]["commands"][0]["output"])
                self.assertIn("No residue", data["purge"]["commands"][0]["output"])
                if broken_bootstrap:
                    self.assertEqual(data["install"]["status"], "skipped")
                    self.assertIn("curl: (22)", data["bootstrap"]["error"])
                    self.assertIn("expect_license=0", purge_scripts[0])
                    self.assertEqual(timeouts, [])
                else:
                    self.assertEqual(timeouts, [2100])
                    self.assertIn("expect_license=1", purge_scripts[0])
                    install = data["install"]["commands"][0]
                    self.assertEqual(install["step"], "install the four databases")
                    self.assertIn("拉取介质 100.0%", install["output"])
                    self.assertIn("安装完成，数据库访问信息", install["output"])
                    self.assertEqual(install["output"].count("***"), len(release.PORTS))
                    for db in release.PORTS:
                        self.assertIn(db + " 运行中", install["output"])
                    self.assertIn("scram-sha-256", data["install"]["commands"][-1]["output"])
                    self.assertIn("[dm8] SELECT 741035 OK", data["native_sql"]["commands"][0]["output"])
                    self.assertTrue(data["jdbc"]["databases"]["kingbase"]["wrong_password_rejected"])

    def test_embedded_program_syntax(self):
        for source in (release.RANGE_SERVER, release.REMOTE_CHECKS):
            ast.parse(source, filename="remote.py", feature_version=(3, 6))
        for source in (release.REMOTE_PREPARE, release.REMOTE_JAVA, release.NATIVE_SQL):
            result = subprocess.run(["bash", "-n"], input=source, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
