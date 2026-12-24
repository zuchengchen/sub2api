"""Offline failure injection. This command never emits acceptance evidence."""
import argparse
import copy
import json
from pathlib import Path
import runpy
import subprocess
import tempfile
from types import SimpleNamespace
import unittest

C = runpy.run_path(Path(__file__).with_name("compare.py"))
CAPTURE = C["CAPTURE"]
check_mac, read_json, compare_case = C["check_mac"], C["read_json"], C["compare_case"]
verify_tests = CAPTURE["verify_tests"]
custom, system = C["MODES"]
digest = "d" * 64
bad = (ValueError, RuntimeError, TypeError, KeyError)


class EvidenceTests(unittest.TestCase):
    def test_product_header_correspondence(self):
        verify = C["check_product_headers"]
        for mac in (False, True):
            base = dict(header_names=["version", "user-agent", "x-extra"], path=C["RESPONSES"],
                        client_version=C["VERSION"], version=C["VERSION"], macos_client=mac,
                        client_ua_sha256=digest)
            row = dict(base)
            verify(row, mac)
            self.assertNotIn("client_ua_sha256", row)
            self.assertNotIn("macos_client", row)
            verify(dict(path=C["TOKEN"], header_names=["content-type"]), mac)
            verify(dict(base, path=C["TOKEN"]), mac)
            for key in ("version", "client_version", "macos_client", "client_ua_sha256"):
                row = dict(base)
                del row[key]
                with self.subTest(missing=key, mac=mac), self.assertRaises(bad):
                    verify(row, mac)
            for extra in (dict(macos_client=not mac), dict(client_ua_sha256=""),
                          dict(path=C["TOKEN"], header_names=["content-type"]),
                          dict(path=C["TOKEN"], version="0.177.3"),
                          dict(header_names=["user-agent", "version", "user-agent"])):
                with self.assertRaises(bad):
                    verify(dict(base, **extra), mac)

    def test_linux_release_and_recorder(self):
        verify = C["check_linux_metadata"]
        for mode in C["MODES"]:
            meta = dict(recorder="backend/tools/codexgolden", tls_mode=mode,
                        codex_version="codex-cli 0.180.0", source_commit=C["COMMIT"],
                        binary_sha256=C["LINUX_BINARY"], models_sha256=C["MODELS"],
                        package_files_sha256=C["LINUX_PACKAGE"], scenarios=C["CASES"],
                        strace_guard=True, outbound_leaks=None)
            verify(meta, mode)
            verify(dict(meta, outbound_leaks=[]), mode)
            for key in ("package_files_sha256", "source_commit", "binary_sha256", "outbound_leaks"):
                row = dict(meta)
                del row[key]
                with self.assertRaises(bad):
                    verify(row, mode)
            for extra in (dict(package_files_sha256=digest), dict(source_commit="b"*40),
                          dict(models_sha256=digest), dict(binary_sha256=digest),
                          dict(recorder="backend/tools/codexgolden gateway"), dict(candidate_transport="go"),
                          dict(gateway_binary_sha256=digest), dict(rust_build="wrong"),
                          dict(go_evidence_sha256={}), dict(source_build_receipt_sha256=digest),
                          dict(codex_version="codex-cli 0.177.3"), dict(strace_guard=False),
                          dict(outbound_leaks=["unexpected"]), dict(scenarios=C["CASES"][:-1])):
                with self.assertRaises(bad):
                    verify(dict(meta, **extra), mode)


class Tests(unittest.TestCase):
    @classmethod
    def invoke(cls, root):
        output = root / "calibration.json"
        env = dict(TMPDIR=str(root), PATH="/usr/bin:/bin", FIXTURE_REPORT=str(output),
                   FIXTURE_CALIBRATION_REFERENCE=str(root))
        env["GOMAXPROCS"] = "1"
        if cls.mode == custom:
            env["CODEXGOLDEN_CUSTOM_CA"] = "1"
        p = subprocess.run([str(cls.recorder), "-test.v",
                            "-test.run=^(TestDirectStates|TestCalibrationProjection|TestDirectContext)$"],
                           timeout=30, env=env, cwd=root, capture_output=True)
        verify_tests(p, [b"TestDirectStates", b"TestCalibrationProjection", b"TestDirectContext"])
        report = read_json(output.read_bytes())
        if report.keys() != {"calibration_only", "sample"} or report["calibration_only"] is not True:
            raise RuntimeError("calibration did not identify itself")
        return report["sample"]

    @classmethod
    def sample(cls, mutate=lambda lines: None, change_sidecar=lambda data: data, terminator=b"\n"):
        with tempfile.TemporaryDirectory() as temp:
            target = Path(temp)
            lines = (cls.reference / "ws_initial.jsonl").read_bytes().splitlines()
            mutate(lines)
            (target / "ws_initial.jsonl").write_bytes(b"\n".join(lines) + terminator)
            (target / "raw").mkdir()
            sidecar = Path("raw/ws_initial-ws-connections.json")
            (target / sidecar).write_bytes(change_sidecar((cls.reference / sidecar).read_bytes()))
            return cls.invoke(target)

    @classmethod
    def setUpClass(cls):
        cls.linux = cls.sample()

    def test_transcript(self):
        transcript = (b"=== RUN   TestLinuxProjection\n"
                      b"--- PASS: TestLinuxProjection (0.22s)\nPASS\n")

        def verify(data, code=0):
            verify_tests(SimpleNamespace(stdout=data, returncode=code), [b"TestLinuxProjection"])

        verify(transcript)
        for broken in (transcript[:-1], transcript + transcript, b"PASS\n",
                       transcript.replace(b"--- PASS", b"--- FAIL"),
                       transcript.replace(b"\n", b"\\\n", 1), transcript.replace(b"\n", b"\\n"),
                       transcript + b"--- FAIL: TestLinuxProjection (0.00s)\n"):
            with self.assertRaises(RuntimeError):
                verify(broken)
        with self.assertRaises(RuntimeError):
            verify(transcript, 1)

    def test_duplicate_escaped_multiline_and_collision(self):
        good = {"message": "0 failures\n--- FAIL: example\nPASS\n\\" + '"', "value": 1}
        self.assertEqual(read_json(json.dumps(good, indent=2)), good)
        for invalid in (b'{"abc":1,"a\\u0062c":1}', b'{"x":1}\n{"x":1}',
                        b'{"x":1', b'{"x":NaN}', b'{"x":1,\\\n"t":42}'):
            with self.assertRaises(bad):
                read_json(invalid)

    def test_reject_real_capture_mutations(self):
        def missing_frame(lines):
            del lines[next(i for i, line in enumerate(lines) if json.loads(line)["kind"] == "ws_message")]

        def change_status(lines):
            i = next(i for i, line in enumerate(lines) if json.loads(line)["kind"] == "ws_handshake")
            row = json.loads(lines[i])
            row["native_response"]["status"] = 403
            lines[i] = json.dumps(row).encode()

        def duplicate_key(lines):
            lines[0] = b'{"seq":1,' + lines[0][1:]

        def stale_version(lines):
            # Startup requests may precede both model reads. Only a model
            # query is guaranteed to carry the version in the core projection.
            i = next(i for i, line in enumerate(lines)
                     if json.loads(line).get("target", "").split("?", 1)[0] == C["MODELS_PATH"])
            stale = lines[i].replace(b"0.180.0", b"0.166.0")
            self.assertNotEqual(stale, lines[i])
            lines[i] = stale

        def swap_rows(lines):
            lines[0], lines[1] = lines[1], lines[0]

        def unknown_route(lines):
            # MCP startup traffic is optional. Always mutate an actual HTTP
            # route and require the projection to reject it.
            i = next((i for i, line in enumerate(lines)
                      if json.loads(line).get("target") == "/backend-api/ps/mcp"), None)
            if i is None:
                i = next(i for i, line in enumerate(lines) if json.loads(line)["kind"] == "http_request")
            row = json.loads(lines[i])
            row["target"] = "/backend-api/ps/unknown"
            lines[i] = json.dumps(row).encode()

        with self.assertRaises(RuntimeError):
            self.sample(terminator=b"")

        for fn in (missing_frame, change_status, duplicate_key, stale_version, swap_rows, unknown_route,
                   lambda lines: lines.append(lines[-1]), lambda lines: lines.pop(0)):
            with self.subTest(case=fn.__name__), self.assertRaises(RuntimeError):
                self.sample(mutate=fn)
        for fn in (lambda raw: raw[:-8], lambda raw: b"{}", lambda raw: raw + raw):
            with self.assertRaises(RuntimeError):
                self.sample(change_sidecar=fn)

    def test_statsig_shape_and_inventory(self):
        route = "/backend-api/wham/statsig/bootstrap"
        self.assertEqual(self.linux["record_order"].count("statsig_bootstrap"), 1)

        def mutate(fn):
            def apply(lines):
                i = next(i for i, raw in enumerate(lines) if json.loads(raw).get("target") == route)
                row = json.loads(lines[i])
                fn(row)
                body = json.dumps(row["body_json"], separators=(",", ":"), ensure_ascii=False)
                row["body_wire_len"] = len(body.encode())
                for h in row["headers"]:
                    if h["name"].lower() == "content-length":
                        h["value"] = str(row["body_wire_len"])
                lines[i] = json.dumps(row, separators=(",", ":"), ensure_ascii=False).encode()
            return apply

        # Re-encoding alone must leave a valid control. Negative bodies have
        # matching lengths so a framing error cannot mask a classifier defect.
        self.assertEqual(self.sample(mutate(lambda r: None))["record_order"], self.linux["record_order"])
        for mutate_row in (
            lambda r: r.update(method="GET"), lambda r: r.update(target=route + "?s=1"),
            lambda r: r.update(hop="gateway_upstream"),
            lambda r: r["tls"].update(server_name="unexpected.invalid"),
            lambda r: next(h for h in r["headers"] if h["name"].lower() in ("host", ":authority")).update(value="unexpected.invalid"),
            lambda r: r["body_json"].update(app_version="0.177.3"),
            lambda r: r["body_json"].update(system_name="macos"),
            lambda r: r["body_json"].update(stable_id=""),
            lambda r: r["body_json"].pop("locale"),
            lambda r: r["body_json"].update(window_type="cli"),
            lambda r: r["body_json"].update(unclassified={}),
        ):
            with self.subTest(mutation=mutate_row), self.assertRaises(RuntimeError):
                self.sample(mutate(mutate_row))
        for count in (0, 2):
            peer = self.peer()
            trace = peer["record_order"]
            i = trace.index("statsig_bootstrap")
            trace[i:i+1] = ["statsig_bootstrap"] * count
            peer["record_count"] = len(trace)
            with self.assertRaises(bad):
                compare_case(peer, self.linux, self.mode)

    def peer(self):
        # An in-memory comparison unit test only. It has neither a package,
        # runner receipt, CI identity nor a valid collection of 12 scenarios.
        case = copy.deepcopy(self.linux)
        for r in case["requests"]:
            if "macos_client" in r:
                r["macos_client"] = True
                r["client_ua_sha256"] = digest
        return case

    def test_permitted_calendar_model_order_and_transport_delta(self):
        peer = self.peer()
        rows = peer["requests"]
        rows[0], rows[1] = rows[1], rows[0]
        rows[-1]["calendar_sha256"] = digest
        rows[-1]["frame"]["wire_len"] += 4
        peer["tls"][0]["client_hello"]["extensions"].reverse()
        delta = compare_case(peer, self.linux, self.mode)
        self.assertEqual(delta["requests"], 5)
        self.assertEqual(delta["tls_differences"][0]["fields"], ["extensions"])
        with self.assertRaises(bad):
            compare_case(peer, self.linux, system if self.mode == custom else custom)

    def test_missing_or_changed_semantics(self):
        for key, value in (("body_sha256", digest), ("events_sha256", digest),
                           ("connection", 298), ("continuation", False),
                           ("headers_sha256", digest), ("input", [])):
            peer = self.peer()
            peer["requests"][-1][key] = value
            with self.subTest(key=key), self.assertRaises(bad):
                compare_case(peer, self.linux, self.mode)
        for mutate in [
            lambda c: c["requests"].pop(),
            lambda c: c["states"].pop(1),
            lambda c: c["requests"][0].update(version="0.166.0"),
            lambda c: c["requests"][-1]["frame"].update(masked=False),
            lambda c: c["requests"][-1]["input"][-1].update(sha256=digest),
            lambda c: c["tls"].append(c["tls"][0]),
            lambda c: c.update(ws_lifecycle_sha256=digest),
        ]:
            peer = self.peer()
            mutate(peer)
            with self.assertRaises(bad):
                compare_case(peer, self.linux, self.mode)

    def test_inventory_accounting(self):
        peer = self.peer()
        peer["record_order"].append("mcp_initialize")
        peer["record_count"] += 1
        report = compare_case(peer, self.linux, self.mode)["full_inventory"]
        self.assertTrue(report["driver_review_required"])
        self.assertEqual(report["macos_minus_linux"], {"mcp_initialize": 1})
        for change in (lambda c: c.pop("record_order"),
                       lambda c: c["record_order"].pop(),
                       lambda c: c["record_order"].remove("ws_frame"),
                       lambda c: c["record_order"].__setitem__(0, "other")):
            peer = self.peer()
            change(peer)
            with self.assertRaises(bad):
                compare_case(peer, self.linux, self.mode)

    def test_incomplete_cannot_pass_as_mac(self):
        raw = C["canonical"]({"calibration_only": True, "sample": self.linux})
        with self.assertRaises(bad):
            check_mac(raw, SimpleNamespace(sha256=C["sha"](raw)), 10)

    def test_wrong_ci_run_stale_repeated_and_truncated(self):
        package = read_json(self.packages.read_bytes())["verified_without_execution"][0]
        target = package["metadata"]["target"]
        arch, = [a for a, bundle in C["BUNDLES"].items() if bundle[0] == target]
        skeleton = dict(contract=1, source=C["COMMIT"], tag=C["TAG"], macos="15.7",
                        target=target, release_sha256=package["sha256"], package=package["files"],
                        os_arch=arch, revision="a" * 40, run="1", attempt="1",
                        recorder_sha256=digest, started_ns=11, finished_ns=12, modes=[])
        expected = SimpleNamespace(run="1", attempt="1", revision="a" * 40, not_before_ns=10)
        for mode in C["MODES"]:
            fingerprint = C["sha"](mode.encode())
            cases = [dict(scenario=name, policy_sha256=digest, records_sha256=fingerprint,
                          ws_lifecycle_sha256=digest, ws_evidence_sha256=digest)
                     for name in C["CASES"]]
            skeleton["modes"].append(dict(trust=mode, cases=cases, os="darwin",
                                          arch={"arm64": "arm64", "x86_64": "amd64"}[arch],
                                          models_sha256=C["MODELS"], version="0.180.0",
                                          local_ca_sha256=fingerprint, recorder_stdout_sha256=digest,
                                          recorder_stderr_sha256=digest))
        def verify(item):
            raw = C["canonical"](item)
            expected.sha256 = C["sha"](raw)
            return check_mac(raw, expected, 20)

        self.assertEqual(verify(skeleton), skeleton)
        for mutate in (lambda d: d.update(started_ns=9), lambda d: d.update(attempt="2"),
                       lambda d: d.update(started_ns=10.5), lambda d: d.update(finished_ns=21),
                       lambda d: d.update(source="f"*40), lambda d: d.update(tag="rust-v0.177.3"),
                       lambda d: d.update(release_sha256=digest),
                       lambda d: d["modes"][0].update(version="0.177.3"),
                       lambda d: d.update(revision="f" * 40), lambda d: d.update(run="2"),
                       lambda d: d["modes"].pop(), lambda d: d["modes"][0]["cases"].pop(),
                       lambda d: d["modes"][0]["cases"].append(d["modes"][0]["cases"][0]),
                       lambda d: d["package"].update({"bin/codex": digest})):
            item = copy.deepcopy(skeleton)
            mutate(item)
            with self.assertRaises(bad):
                verify(item)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("recorder", "reference", "packages"):
        parser.add_argument("--" + name, required=True, type=lambda p: Path(p).resolve(strict=True))
    parser.add_argument('--mode', choices=C['MODES'], default=system)
    args = parser.parse_args()
    Tests.mode = args.mode
    Tests.reference, Tests.recorder, Tests.packages = args.reference, args.recorder, args.packages
    unittest.main(argv=["test_compare"], verbosity=2)
