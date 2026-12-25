"""Offline failure injection. This command never emits acceptance evidence."""
import argparse
import copy
import json
import os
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


def h2_frame(i, name, flags, stream, length, **extra):
    return dict(index=i, type=C["H2_TYPES"].index(name), type_name=name,
                flags=flags, stream_id=stream, length=length, **extra)


def sample_physical(name, mode):
    # A small unit-test projection for the proof and provenance checks only.
    # No real responses, TLS or platform authority. It cannot pass lifecycle().
    states = C["STATES"][name].split()
    ops = ["statsig_bootstrap", "models", "models"]
    for state in states:
        if state.startswith("upgrade"):
            ops.append("ws_upgrade")
        elif state == "refresh":
            ops.extend(("refresh", "statsig_bootstrap"))
        else:
            ops.append("ws_frame" if name.startswith("ws_") else "responses")
    routes = {v: k for k, v in C["CORE"].items()}
    usage = [dict(input_tokens=10, output_tokens=2, total_tokens=12) for s in states
             if s in ("completed", "compact", "tool")]
    terminal = dict(contract=1, task_started=1, task_complete=1, assistant_messages=1,
                    same_turn=True, answer_matches=True, usage_matches=True, usage=usage)
    rows, bindings, ends = [], [], {}
    for seq, route in enumerate(ops, 1):
        if route in routes:
            kind, method, path = routes[route]
            row = dict(kind=kind, method=method, path=path)
            rows.append(row)
        if route == "ws_frame":
            row.update(connection=ws, index=0, protocol="")
            continue
        if route == "ws_upgrade":
            ws = seq
        h2 = mode == custom and route != "ws_upgrade"
        protocol = "HTTP/2.0" if h2 else "HTTP/1.1"
        bindings.append(dict(seq=seq, connection=seq, index=1, protocol=protocol, stream_id=int(h2)))
        if route in routes:
            row.update(connection=seq, index=1, protocol=protocol)
            if h2:
                row["h2"] = dict(stream_id=1, settings=[dict(id=1, value=4096)],
                                  connection_window_increment=64)
        if h2:
            post = route in ("responses", "refresh", "statsig_bootstrap")
            frames = [h2_frame(1, "SETTINGS", 0, 0, 6),
                      h2_frame(2, "WINDOW_UPDATE", 0, 0, 4, window_increment=64),
                      h2_frame(3, "HEADERS", 4 if post else 5, 1, 77)]
            if post:
                frames.append(h2_frame(4, "DATA", 1, 1, 15))
            ends[str(seq)] = dict(frame_trace_version=1, frame_direction="client_to_fixture",
                                  frame_trace_limit=1024, frame_trace_overflow=False, frames=frames,
                                  phase="frame", partial_bytes=0, completed_frames=len(frames),
                                  pending_streams=None, clean_peer_close=True)
    return dict(scenario=name, states=states, requests=rows, record_order=ops,
                record_count=len(ops), request_bindings=bindings,
                h2_connection_ends=ends, cli_terminal=terminal)


class PhysicalTests(unittest.TestCase):
    def test_direct_proof_and_terminal(self):
        for mode in C["MODES"]:
            for name in C["CASES"]:
                c = sample_physical(name, mode)
                result = C["case_proof"](c, mode)
                self.assertEqual(result["mandatory_review"], [])
                for key in ("cli_terminal", "request_bindings", "h2_connection_ends"):
                    self.assertEqual(result[key], c[key])
                    with self.subTest(name=name, mode=mode, missing=key), self.assertRaises(bad):
                        C["case_proof"]({k: v for k, v in c.items() if k != key}, mode)
                for change in (dict(usage=[]), dict(usage=c["cli_terminal"]["usage"]*2),
                               dict(answer_matches=False), dict(same_turn=False), dict(usage_matches=False),
                               dict(contract=True), dict(task_started=1.0), dict(task_complete=2),
                               dict(assistant_messages=0), dict(unexpected=True)):
                    broken = dict(c, cli_terminal=dict(c["cli_terminal"], **change))
                    with self.assertRaises(bad):
                        C["case_proof"](broken, mode)
                c["cli_terminal"]["usage"][0]["total_tokens"] = 11
                with self.assertRaises(bad):
                    C["case_proof"](c, mode)

    def test_request_binding(self):
        for mode in C["MODES"]:
            c = sample_physical("ws_initial", mode)
            for mutate in (lambda a: a.pop(), lambda a: a.append(a[0]), lambda a: a.reverse(),
                           lambda a: a[0].update(seq=True), lambda a: a[1].update(connection=9),
                           lambda a: a[2].update(index=2), lambda a: a[0].update(extra=1),
                           lambda a: a[0].update(stream_id=2), lambda a: a[3].update(stream_id=1),
                           lambda a: a[1].update(protocol="WS"), lambda a: a[0].update(connection=4)):
                b = copy.deepcopy(c["request_bindings"])
                mutate(b)
                with self.assertRaises(bad):
                    C["case_proof"](dict(c, request_bindings=b), mode)

    def test_physical_order_independent_of_handler_order(self):
        c = sample_physical("http_fallback_tool_loop", custom)
        first, second = c["request_bindings"][-2:]
        ends = c["h2_connection_ends"]
        end = ends[str(second["connection"])]
        del ends[str(first["connection"])]
        # Stream 3's handler wins, although HEADERS for stream 1 arrived first.
        first.update(index=2, stream_id=3, connection=second["connection"])
        row = c["requests"][-2]
        row.update(index=2, connection=second["connection"])
        row["h2"]["stream_id"] = 3
        end["frames"].extend([h2_frame(5, "HEADERS", 0, 3, 74),
                              h2_frame(6, "CONTINUATION", 4, 3, 12),
                              h2_frame(7, "DATA", 1, 3, 22)])
        end["completed_frames"] = 7
        self.assertFalse(C["case_proof"](c, custom)["mandatory_review"])
        row["index"] = first["index"] = 1
        with self.assertRaises(bad):
            C["case_proof"](c, custom)

    def test_core_reset_and_incomplete_frames(self):
        c = sample_physical("http_fallback_tool_loop", custom)
        # A CANCEL after a complete final request is still a core-stream failure.
        for mutate in (
            lambda e: e.update(clean_peer_close=1), lambda e: e.update(frame_trace_version=True),
            lambda e: e.update(frame_trace_limit=1023), lambda e: e.update(frame_trace_overflow=True),
            lambda e: e.update(completed_frames=3), lambda e: e.update(partial_bytes=1),
            lambda e: e.update(pending_streams=[1]), lambda e: e.update(phase="preface"),
            lambda e: e.update(frame_direction="other"), lambda e: e.pop("frames"),
            lambda e: e["frames"][2].update(stream_id=3), lambda e: e["frames"][2].update(index=2),
            lambda e: e["frames"][0].update(flags=1), lambda e: e["frames"][0].update(length=12),
            lambda e: e["frames"][1].update(window_increment=65), lambda e: e.update(extra=0),
            lambda e: e["frames"][3].update(flags=0), lambda e: e["frames"][3].update(length=0),
            lambda e: e["frames"][3].update(type_name="HEADERS"),
            lambda e: e["frames"][2].update(flags=0), lambda e: e["frames"][0].update(error_code=0),
            lambda e: e["frames"][0].update(reserved_stream_bit=False),
            lambda e: e["frames"][3].update(length=1 << 24),
            lambda e: e["frames"].append(h2_frame(5, "RST_STREAM", 0, 1, 4, error_code=8)),
            lambda e: e["frames"].append(h2_frame(5, "HEADERS", 5, 3, 10)),
            lambda e: e["frames"].append(h2_frame(5, "GOAWAY", 0, 0, 8, error_code=0)),
        ):
            broken = copy.deepcopy(c)
            end = broken["h2_connection_ends"][str(c["record_count"])]
            mutate(end)
            if len(end.get("frames", [])) == 5:
                end["completed_frames"] = 5
            with self.assertRaises(bad):
                C["case_proof"](broken, custom)
        for key in ("01", "4"):
            broken = copy.deepcopy(c)
            ends = broken["h2_connection_ends"]
            ends[key] = ends["1"]
            with self.assertRaises(bad):
                C["case_proof"](broken, custom)
        del c["h2_connection_ends"]["1"]
        with self.assertRaises(bad):
            C["case_proof"](c, custom)

    def test_driver_reset_requires_review_and_keeps_frames(self):
        c = sample_physical("ws_initial", custom)
        ends = c["h2_connection_ends"]
        end = ends["1"]
        end["frames"].extend([h2_frame(5, "RST_STREAM", 0, 1, 4, error_code=8),
                              h2_frame(6, "GOAWAY", 0, 0, 8, error_code=0, last_stream_id=0)])
        end["completed_frames"] = 6
        ends["9"] = dict(end, frames=[], phase="preface", completed_frames=0, clean_peer_close=False)
        proof = C["case_proof"](c, custom)
        self.assertEqual(proof["h2_connection_ends"], ends)
        self.assertEqual(proof["mandatory_review"], [
            dict(reason="driver_rst_stream", connection=1, stream=1, route="statsig_bootstrap",
                 seq=1, error_code=8, frame=5),
            dict(reason="h2_close_unconfirmed", connection=9)])
        self.assertTrue(C["record_comparison"](c, c, dict(macos=proof, linux=proof))["driver_review_required"])
        end["frames"][-2]["stream_id"] = 3
        with self.assertRaises(bad):
            C["case_proof"](c, custom)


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
    def sample(cls, mutate=lambda lines: None, change_sidecar=lambda data: data, terminator=b"\n",
               change_h2=lambda data: data, change_session=lambda data: data):
        with tempfile.TemporaryDirectory() as temp:
            target = Path(temp)
            lines = (cls.reference / "ws_initial.jsonl").read_bytes().splitlines()
            mutate(lines)
            (target / "ws_initial.jsonl").write_bytes(b"\n".join(lines) + terminator)
            (target / "raw").mkdir()
            sidecar = Path("raw/ws_initial-ws-connections.json")
            (target / sidecar).write_bytes(change_sidecar((cls.reference / sidecar).read_bytes()))
            sidecar = Path("raw/ws_initial-h2-connection-ends.json")
            (target / sidecar).write_bytes(change_h2((cls.reference / sidecar).read_bytes()))
            sessions = cls.reference / "raw/ws_initial-sandbox/home/.codex/sessions"
            rollout, = sessions.rglob("*.jsonl")
            if not rollout.is_file() or rollout.resolve() != rollout:
                raise RuntimeError("unexpected calibration session")
            destination = target / rollout.relative_to(cls.reference)
            destination.parent.mkdir(parents=True)
            destination.write_bytes(change_session(rollout.read_bytes()))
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
        for fn in (lambda raw: b"", lambda raw: raw.rstrip()[:-1], lambda raw: raw + raw):
            with self.assertRaises(RuntimeError):
                self.sample(change_h2=fn)
        for fn in (lambda raw: b"", lambda raw: raw[:-10], lambda raw: raw + raw):
            with self.assertRaises(RuntimeError):
                self.sample(change_session=fn)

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
        # The allowed model permutation preserves each row's physical binding.
        pair = [b for b in peer["request_bindings"] if peer["record_order"][b["seq"] - 1] == "models"]
        pair[0]["connection"], pair[1]["connection"] = pair[1]["connection"], pair[0]["connection"]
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
        conn = 1 + max([b["connection"] for b in peer["request_bindings"]] +
                       [int(k) for k in peer["h2_connection_ends"]])
        sample = sample_physical("ws_initial", self.mode)
        b = sample["request_bindings"][0]
        peer["request_bindings"].append(dict(b, seq=peer["record_count"], connection=conn))
        if self.mode == custom:
            peer["h2_connection_ends"][str(conn)] = sample["h2_connection_ends"]["1"]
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
            cases = [dict(sample_physical(name, mode), policy_sha256=digest, records_sha256=fingerprint,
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
                       lambda d: d["modes"][0]["cases"][0].pop("h2_connection_ends"),
                       lambda d: d["modes"][1]["cases"][0].pop("request_bindings"),
                       lambda d: d["modes"][0]["cases"][1].pop("cli_terminal"),
                       lambda d: d["package"].update({"bin/codex": digest})):
            item = copy.deepcopy(skeleton)
            mutate(item)
            with self.assertRaises(bad):
                verify(item)


def load_tests(loader, tests, pattern):
    """Keep direct, single-mode runs and require both fixtures in discovery."""
    if __name__ == "__main__":
        return tests

    def path(name):
        value = os.environ.get("CODEXGOLDEN_" + name)
        if not value or not Path(value).is_absolute():
            raise RuntimeError("Missing absolute path for CODEXGOLDEN_" + name)
        return Path(value).resolve(strict=True)

    recorder = path("RECORDER")
    packages = path("PACKAGES")
    references = (path("CUSTOM_REFERENCE"), path("SYSTEM_REFERENCE"))
    if references[0].samefile(references[1]):
        raise RuntimeError("Trust environments require separate references")
    result = unittest.TestSuite(case for group in tests for case in group
                                if not isinstance(case, Tests))
    for mode, reference in zip((custom, system), references):
        configured = type("Calibration_" + mode, (Tests,), dict(
            __module__=__name__, mode=mode, recorder=recorder,
            reference=reference, packages=packages))
        result.addTests(loader.loadTestsFromTestCase(configured))
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("recorder", "reference", "packages"):
        parser.add_argument("--" + name, required=True, type=lambda p: Path(p).resolve(strict=True))
    parser.add_argument('--mode', choices=C['MODES'], default=system)
    args = parser.parse_args()
    Tests.mode = args.mode
    Tests.reference, Tests.recorder, Tests.packages = args.reference, args.recorder, args.packages
    unittest.main(argv=["test_compare"], verbosity=2)
