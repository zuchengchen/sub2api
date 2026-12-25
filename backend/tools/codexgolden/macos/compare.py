"""Offline comparison of one pinned macOS artifact and two local direct captures."""
import argparse
from collections import Counter
from datetime import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
CAPTURE = runpy.run_path(HERE / "capture.py")
BUNDLES, COMMIT, MODELS, TAG, CASES, MODES = (
    CAPTURE[k] for k in ("BUNDLES", "COMMIT", "MODELS", "TAG", "CASES", "MODES"))
check = CAPTURE["check"]
VERSION = "0.180.0"
# These pins belong to the offline verifier, independently of the branch
# supplying capture.py and the direct-only Go projection.
RELEASE_SOURCE = "cc8ab2ea5654c15673ca3095fee461c88429a0c3"
RELEASE_MODELS = "46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb"
MAC_BUNDLES = "45ee2ee5d90521e384855a5199729ba58ddc0fb86b34ce0851e152537e9d1e94"
LINUX_BINARY = "046cfe6da4cb02263537141873d63f8a7b457062aabc4a47d99a08c37ccec51b"
# SHA-256 of canonical JSON for the six path/digest pairs in matrixPackage.
LINUX_PACKAGE = "56d8f9a4d7735050a38fb52d07de0b4467bf8f43efb34681bf2fbe899c42c5be"
MODELS_PATH = "/backend-api/codex/models"
RESPONSES = "/backend-api/codex/responses"
TOKEN = "/oauth/token"
SHA = re.compile("[0-9a-f]{64}")
STATES = {
    "ws_initial": "upgrade_101 prewarm completed",
    "ws_tool_loop": "upgrade_101 prewarm tool completed",
    "http_fallback_tool_loop": "upgrade_426 tool completed",
    "http_unauthorized_refresh": "upgrade_426 unauthorized unauthorized refresh completed",
    "ws_unauthorized_refresh": "upgrade_401 upgrade_401 refresh upgrade_101 completed",
    "ws_compaction": "upgrade_101 prewarm tool compact completed",
}


def unique(pairs):
    result = {}
    for key, value in pairs:
        check(key not in result, "duplicate JSON field")
        result[key] = value
    return result


def invalid_constant(_):
    raise ValueError("non-finite JSON number")


def read_json(data):
    return json.loads(data, object_pairs_hook=unique, parse_constant=invalid_constant)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def hashed(value):
    check(type(value) is str and SHA.fullmatch(value), "missing digest")


def positive(value):
    return type(value) is int and value > 0


def check_mode(report, mode, os_name, arch):
    check(report["os"] == os_name and report["arch"] == arch
          and report["trust"] == mode and report["version"] == VERSION
          and report["models_sha256"] == MODELS, "platform, CLI, model or trust mismatch")
    check([row["scenario"] for row in report["cases"]] == CASES, "missing/repeated cases")
    for key in (["local_ca_sha256", "recorder_stdout_sha256", "recorder_stderr_sha256"]
                if os_name == "darwin" else ["meta_sha256"]):
        hashed(report[key])
    for case in report["cases"]:
        if os_name == "darwin":
            hashed(case["policy_sha256"])
        for key in ("records_sha256", "ws_lifecycle_sha256", "ws_evidence_sha256"):
            hashed(case[key])
        try:
            case_proof(case, mode)
        except (KeyError, TypeError, ValueError, RuntimeError) as exc:
            reason = str(exc) if isinstance(exc, RuntimeError) else "malformed physical evidence"
            raise RuntimeError(f"{os_name}/{mode}/{case['scenario']}: {reason}") from None


def check_mac(raw, expected, now_ns):
    check(TAG == "rust-v" + VERSION and COMMIT == RELEASE_SOURCE and MODELS == RELEASE_MODELS
          and CAPTURE["ANNOTATION"] == "3faccb326e929ab5f813ba00237b1b598b3fc618"
          and sha(canonical(BUNDLES)) == MAC_BUNDLES, "unverified recording release")
    check(CASES == list(STATES) and MODES == ["custom_ca_rustls_h2", "system_roots_namespace"],
          "unexpected recording matrix")
    check(sha(raw) == expected.sha256, "artifact digest")
    report = read_json(raw)
    arch = report["os_arch"]
    target, archive, manifest = BUNDLES[arch]
    check(report["target"] == target and report["release_sha256"] == archive and
          sha(canonical(report["package"])) == manifest, "package provenance")
    check(report["contract"] == 1 and type(report["contract"]) is int and
          report["tag"] == TAG and report["source"] == COMMIT, "source provenance")
    check(re.fullmatch(r"15[.][0-9]+(?:[.][0-9]+)?", report["macos"]), "unexpected runner OS")
    for key, pattern in (("revision", "[0-9a-f]{40}"), ("run", "[1-9][0-9]*"),
                         ("attempt", "[1-9][0-9]*")):
        check(report[key] == getattr(expected, key) and re.fullmatch(pattern, report[key]),
              "wrong CI revision, run or attempt")
    hashed(report["recorder_sha256"])
    check(positive(expected.not_before_ns) and positive(report["started_ns"])
          and positive(report["finished_ns"]) and
          expected.not_before_ns <= report["started_ns"] < report["finished_ns"] <= now_ns,
          "outside the expected capture window")
    check(len(report["modes"]) == len(MODES), "wrong number of trust environments")
    for mode, result in zip(MODES, report["modes"]):
        check_mode(result, mode, "darwin", {"arm64": "arm64", "x86_64": "amd64"}[arch])
    check(len({m["local_ca_sha256"] for m in report["modes"]}) == len(MODES), "reused CA")
    for a, b in zip(*(m["cases"] for m in report["modes"])):
        check(a["records_sha256"] != b["records_sha256"], "reused scenario")
    return report


def checked_states(case):
    name, states = case["scenario"], case["states"]
    allowed = [STATES[name].split()]
    if name == "ws_unauthorized_refresh":
        allowed.append(allowed[0][:-1] + ["prewarm", "completed"])
    check(states in allowed, "incomplete lifecycle")
    return states


def lifecycle(case):
    name, states = case["scenario"], checked_states(case)
    requests = case["requests"]
    check(case["model_reads"] == 2 and len(requests) == 2 + len(states), "request count")
    models = [r for r in requests if r["path"] == MODELS_PATH]
    check(len(models) == 2 and models[0]["connection"] != models[1]["connection"] and
          all(r["kind"] == "http_request" and r["method"] == "GET" and r["index"] == 1
              for r in models), "independent model reads")
    # Only the two independent model clients may arrive in either order.
    # Keep their positions relative to all other traffic.
    pair = iter(sorted(models, key=lambda r: r["headers_sha256"]))
    requests = [next(pair) if r["path"] == MODELS_PATH else r for r in requests]
    socket = None
    turns = [r for r in requests if r["path"] != MODELS_PATH]
    for r, state in zip(turns, states):
        hashed(r["events_sha256"])
        if state.startswith("upgrade_"):
            check((r["kind"], r["method"], r["path"], r["status"]) ==
                  ("ws_handshake", "GET", RESPONSES, int(state[8:])), "upgrade")
            if state == "upgrade_101":
                socket = r["connection"]
        elif state == "refresh":
            check((r["kind"], r["method"], r["path"], r["status"]) ==
                  ("http_request", "POST", TOKEN, 200), "refresh")
            hashed(r["grant_sha256"])
        else:
            check(r["status"] == (401 if state == "unauthorized" else 200), "turn status")
            if name.startswith("ws_"):
                check(r["kind"] == "ws_message" and r["connection"] == socket and
                      not r["method"] and not r["path"] and not r["protocol"], "WS binding")
                frame = r["frame"]
                check(frame["opcode"] == 1 and frame["compressed"] is True and
                      frame["masked"] is True and positive(frame["fragments"]) and
                      positive(frame["wire_len"]), "WS frame")
            else:
                check((r["kind"], r["method"], r["path"]) ==
                      ("http_request", "POST", RESPONSES), "HTTP fallback")
            hashed(r["body_sha256"])
            hashed(r["body_order_sha256"])
            check({"model", "reasoning", "input"} <= r["fields_sha256"].keys(),
                  "required request fields")
            for value in r["fields_sha256"].values():
                hashed(value)
            check(type(r["input"]) is list and type(r["continuation"]) is bool,
                  "input or continuation")
            for item in r["input"]:
                hashed(item["sha256"])
            check(r["continuation"] == ("previous_response_id" in r["fields_sha256"]),
                  "continuation presence")
            if state == "prewarm":
                check(not r["continuation"] and not r["input"], "prewarm")
    return requests


def check_product_headers(row, mac):
    names = row["header_names"]
    check(type(names) is list and all(type(n) is str and n == n.lower() for n in names),
          "invalid header list")
    # Token exchange need not send either field. If present, validate it just
    # as strictly. Every other HTTP request and WS handshake needs both.
    optional = row["path"] == TOKEN
    ua, version = names.count("user-agent"), names.count("version")
    check(ua <= 1 and version <= 1 and (optional or ua == version == 1),
          "product headers")
    check(all((k in row) == bool(ua) for k in ("client_version", "client_ua_sha256", "macos_client"))
          and ("version" in row) == bool(version), "incomplete or unbound identity")
    if ua:
        check(row["client_version"] == VERSION and row.pop("macos_client") is mac,
              "client platform or version")
        hashed(row.pop("client_ua_sha256"))
    if version:
        check(row["version"] == VERSION, "protocol version")


def transport(case, mode, mac):
    requests = lifecycle(case)
    tls = {t["connection"]: t["client_hello"] for t in case["tls"]}
    check(len(tls) == len(case["tls"]) and set(tls) == {r["connection"] for r in requests},
          "missing, repeated, or unbound ClientHello")
    aliases, connections, normalized, streams = {}, [], [], set()
    for req in requests:
        row = dict(req)
        conn = row["connection"]
        check(positive(conn), "bad connection")
        hello = tls[conn]
        check(hello["raw_hex"] == "" and hello["lane"] == "" and "server_name" not in hello
              and hello["legacy_version"] == 771 and hello["cipher_suites"]
              and hello["extensions"] and 0 in hello["extensions"], "TLS evidence")
        if conn not in aliases:
            connections.append(hello)
            aliases[conn] = len(connections)
        row["connection"] = aliases[conn]
        hashed(row["headers_sha256"])
        if row["kind"] != "ws_message":
            check_product_headers(row, mac)
            if row["kind"] == "http_request" and mode == MODES[0]:
                check(row["protocol"] == "HTTP/2.0" and "h2" in hello.get("alpn", []),
                      "missing HTTP/2")
                stream = row["h2"]["stream_id"]
                check(positive(stream) and stream % 2 == 1 and (conn, stream) not in streams
                      and row["h2"]["settings"], "invalid HTTP/2 stream")
                streams.add((conn, stream))
            else:
                check(row["protocol"] == "HTTP/1.1" and "h2" not in row, "HTTP/1.1")
        else:
            row["frame"] = dict(row["frame"])
            del row["frame"]["wire_len"]
        if "calendar_sha256" in row:
            hashed(row["calendar_sha256"])
            row["calendar_sha256"] = "<calendar>"
        normalized.append(row)
    return normalized, connections


CORE = {("http_request", "GET", MODELS_PATH): "models",
        ("http_request", "POST", RESPONSES): "responses",
        ("http_request", "POST", TOKEN): "refresh",
        ("ws_handshake", "GET", RESPONSES): "ws_upgrade",
        ("ws_message", "", ""): "ws_frame"}
DRIVER = {"account_check", "user_settings", "plugins_installed", "plugins_suggested",
          "plugins_featured", "analytics", "mcp_initialize", "statsig_bootstrap"}


def record_order(case):
    trace = case["record_order"]
    count = case["record_count"]
    check(type(trace) is list and positive(count) and len(trace) == count,
          "incomplete record inventory")
    check(all(type(v) is str and (v in DRIVER or v in CORE.values()) for v in trace),
          "unclassified direct operation")
    expected = [CORE.get((r["kind"], r["method"], r["path"])) for r in case["requests"]]
    check([v for v in trace if v not in DRIVER] == expected, "unbound core request")
    refresh = case["scenario"] in ("http_unauthorized_refresh", "ws_unauthorized_refresh")
    positions = [i for i, v in enumerate(trace) if v == "statsig_bootstrap"]
    check(len(positions) == 1 + int(refresh) and trace.count("refresh") == int(refresh),
          "Statsig count or refresh ownership")
    check(any(v in ("ws_upgrade", "responses") for v in trace) and
          positions[0] < next(i for i, v in enumerate(trace) if v in ("ws_upgrade", "responses")),
          "late Statsig startup")
    if refresh:
        check(positions[0] < trace.index("refresh") < positions[1], "Statsig refresh order")
    return trace


H2_TYPES = ("DATA", "HEADERS", "PRIORITY", "RST_STREAM", "SETTINGS", "PUSH_PROMISE",
            "PING", "GOAWAY", "WINDOW_UPDATE", "CONTINUATION")
H2_END = {"frame_trace_version", "frame_direction", "frame_trace_limit", "frame_trace_overflow",
          "frames", "phase", "partial_bytes", "completed_frames", "pending_streams", "clean_peer_close"}
FRAME_FIELDS = {"index", "type", "type_name", "flags", "stream_id", "length"}
FRAME_EXTRA = {3: {"error_code"}, 7: {"error_code", "last_stream_id"}, 8: {"window_increment"}}


def uint(value, bits=32):
    check(type(value) is int and 0 <= value < 1 << bits, "invalid physical evidence number")
    return value


def check_frame(f, pos):
    typ, flags = uint(f["type"], 8), uint(f["flags"], 8)
    sid, size = uint(f["stream_id"], 31), uint(f["length"], 24)
    check(typ < len(H2_TYPES) and H2_TYPES[typ] == f["type_name"] and
          uint(f["index"]) == pos, "invalid H2 frame type or sequence")
    keys = FRAME_FIELDS | FRAME_EXTRA.get(typ, set())
    if "reserved_stream_bit" in f:
        check(f["reserved_stream_bit"] is True, "invalid reserved bit")
        keys.add("reserved_stream_bit")
    check(f.keys() == keys, "wrong H2 frame fields")
    check(typ != 5 and (typ == 8 or bool(sid) == (typ not in (4, 6, 7))), "wrong H2 frame scope")
    if typ in (2, 3, 6, 8):
        check(size == {2: 5, 3: 4, 6: 8, 8: 4}[typ], "invalid H2 control length")
    if typ in (3, 7):
        uint(f["error_code"])
    if typ == 7:
        uint(f["last_stream_id"], 31)
        check(size >= 8, "short H2 GOAWAY")
    if typ == 8:
        check(uint(f["window_increment"], 31) > 0, "invalid H2 window increment")
    if typ == 4:
        check(size % 6 == 0 and not (size and flags & 1), "invalid SETTINGS length")
    return typ, flags, sid, size


def check_h2_end(conn, end, streams, review):
    # A handler can run later than a higher numbered stream. Bind the ordinal
    # to the first physical HEADERS, never to the order handlers ran.
    frames = end["frames"]
    check(end.keys() == H2_END and uint(end["frame_trace_version"]) == 1 and
          end["frame_direction"] == "client_to_fixture" and uint(end["frame_trace_limit"]) == 1024 and
          end["frame_trace_overflow"] is False and type(frames) is list and len(frames) <= 1024 and
          uint(end["completed_frames"]) == len(frames) and uint(end["partial_bytes"]) == 0 and
          end["pending_streams"] in (None, []) and type(end["clean_peer_close"]) is bool and
          (end["phase"] == "frame" or (end["phase"] == "preface" and not frames and not streams)),
          "invalid H2 end or incomplete frame trace")
    if not end["clean_peer_close"] or not frames:
        review.append(dict(reason="h2_close_unconfirmed" if not end["clean_peer_close"] else "empty_h2",
                           connection=conn))
    pending, seen, resets, data = set(), set(), set(), set()
    continuation = highest = settings = window = 0
    for pos, f in enumerate(frames, 1):
        typ, flags, sid, size = check_frame(f, pos)
        if pos == 1:
            check(typ == 4 and not flags & 1, "missing initial SETTINGS")
        check((typ == 9 and continuation and sid == continuation) or
              (typ != 9 and not continuation), "broken H2 header block")
        if "reserved_stream_bit" in f or (typ == 0 and flags & 8):
            review.append(dict(reason="h2_frame_flags", connection=conn, frame=pos))
        if typ in (1, 9):
            continuation = 0 if flags & 4 else sid
        if typ == 4 and not flags & 1:
            settings += size // 6
        elif typ == 8 and not sid and not seen:
            window += f["window_increment"]
        elif typ == 1:
            if sid in seen:
                check(sid in pending and flags & 1, "unexpected H2 trailers")
            else:
                check(sid > highest and sid in streams, "reordered or unbound HEADERS")
                highest = sid
                seen.add(sid)
                pending.add(sid)
                binding, _, row = streams[sid]
                check(binding["index"] == len(seen), "wrong HEADERS ordinal")
                if row is not None:
                    h2 = row["h2"]
                    check(h2.keys() == {"settings", "connection_window_increment", "stream_id"} and
                          type(h2["settings"]) is list and len(h2["settings"]) == settings > 0 and
                          uint(h2["connection_window_increment"]) == window, "H2 settings or window mismatch")
                    for item in h2["settings"]:
                        check(type(item) is dict and item.keys() == {"id", "value"}, "invalid setting")
                        uint(item["id"], 16)
                        uint(item["value"])
            if flags & 1:
                pending.remove(sid)
        elif typ == 0:
            check(sid in pending, "DATA outside open request")
            if size:
                data.add(sid)
            if flags & 1:
                pending.remove(sid)
        elif typ == 3:
            check(sid in seen and sid not in resets, "unbound or duplicate RST_STREAM")
            binding, route, _ = streams[sid]
            check(route in DRIVER, f"core RST_STREAM on connection {conn} stream {sid} frame {pos}")
            review.append(dict(reason="driver_rst_stream", connection=conn, stream=sid,
                               seq=binding["seq"], route=route, error_code=f["error_code"], frame=pos))
            pending.discard(sid)
            resets.add(sid)
        elif typ == 7 and f["error_code"]:
            review.append(dict(reason="goaway_error", connection=conn, error_code=f["error_code"], frame=pos))
    check(not pending and not continuation and seen == streams.keys(), "incomplete H2 stream coverage")
    for sid, (_, route, _) in streams.items():
        if route not in DRIVER:
            check((sid in data) == (route in ("responses", "refresh")), "core H2 DATA coverage")


def case_proof(case, mode):
    trace = record_order(case)
    bindings, ends, terminal = (case[k] for k in ("request_bindings", "h2_connection_ends", "cli_terminal"))
    check(mode in MODES and type(bindings) is list and type(ends) is dict and
          len(bindings) == len(trace) - trace.count("ws_frame"), "missing request bindings")
    usage = [dict(input_tokens=10, output_tokens=2, total_tokens=12) for state in checked_states(case)
             if state in ("tool", "compact", "completed")]
    expected = dict(contract=1, task_started=1, task_complete=1, assistant_messages=1,
                    same_turn=True, answer_matches=True, usage_matches=True, usage=usage)
    check(canonical(terminal) == canonical(expected), "incomplete CLI terminal or usage")
    protocols, streams, h1_indices, review = {}, {}, Counter(), []
    requests, ordered = iter(case["requests"]), iter(bindings)
    for pos, route in enumerate(trace, 1):
        row = None if route in DRIVER else next(requests)
        if route == "ws_frame":
            check(uint(row["index"]) == 0 and "h2" not in row, "unexpected WS frame binding")
            continue
        b = next(ordered)
        check(type(b) is dict and b.keys() == {"seq", "connection", "index", "protocol", "stream_id"} and
              uint(b["seq"]) == pos and positive(b["connection"]) and positive(b["index"]),
              "incorrect request binding")
        conn, index, protocol = b["connection"], b["index"], b["protocol"]
        sid = uint(b["stream_id"], 31)
        check(protocol in ("HTTP/1.1", "HTTP/2.0") and protocols.setdefault(conn, protocol) == protocol,
              "invalid or mixed protocol")
        if row is not None:
            check(positive(row["connection"]) and positive(row["index"]) and
                  (conn, index, protocol) == (row["connection"], row["index"], row["protocol"]),
                  "core request ownership mismatch")
            check(protocol == ("HTTP/2.0" if mode == MODES[0] and route != "ws_upgrade" else "HTTP/1.1"),
                  "core request transport mismatch")
        if protocol == "HTTP/1.1":
            h1_indices[conn] += 1
            check(sid == 0 and index == h1_indices[conn] and (row is None or "h2" not in row),
                  "HTTP/1.1 ordinal or stream")
        else:
            group = streams.setdefault(conn, {})
            check(mode == MODES[0] and sid % 2 and sid not in group and
                  (row is None or uint(row["h2"]["stream_id"], 31) == sid), "invalid H2 stream ownership")
            group[sid] = b, route, row
    check(bool(ends) == (mode == MODES[0]) and all(str(conn) in ends for conn in streams),
          "missing or unexpected H2 lifecycle")
    for key, end in ends.items():
        check(type(key) is str and re.fullmatch("[1-9][0-9]*", key), "invalid H2 connection")
        conn = int(key)
        check(protocols.get(conn) != "HTTP/1.1", "H2 lifecycle on HTTP/1.1")
        check_h2_end(conn, end, streams.get(conn, {}), review)
    return dict(request_bindings=bindings, h2_connection_ends=ends, cli_terminal=terminal,
                mandatory_review=review)


def record_comparison(mac, linux, proof):
    left, right = record_order(mac), record_order(linux)
    a, b = Counter(left), Counter(right)
    delta = {k: a[k] - b[k] for k in sorted(a.keys() | b.keys()) if a[k] != b[k]}
    return dict(macos=left, linux=right, macos_count=len(left), linux_count=len(right),
                macos_minus_linux=delta, order_matches=left == right,
                driver_review_required=left != right or any(p["mandatory_review"] for p in proof.values()))


def compare_case(mac, linux, mode):
    check(mac["scenario"] == linux["scenario"] and mac["states"] == linux["states"],
          "different state sequence")
    check(mac["ws_lifecycle_sha256"] == linux["ws_lifecycle_sha256"], "WS lifecycle")
    left, l_tls = transport(mac, mode, True)
    right, r_tls = transport(linux, mode, False)
    proof = dict(macos=case_proof(mac, mode), linux=case_proof(linux, mode))
    inventory = record_comparison(mac, linux, proof)
    differences = []
    for i, (a, b) in enumerate(zip(left, right, strict=True)):
        if canonical(a) != canonical(b):
            # Never print header values or arbitrary input from a receipt.
            fields = [key for key in ("body_sha256", "body_order_sha256", "input",
                      "headers_sha256", "header_names", "connection", "frame", "h2",
                      "index", "events_sha256", "protocol", "continuation",
                      "fields_sha256", "grant_sha256", "encoding", "status",
                      "client_version", "version", "kind", "path", "method")
                      if a.get(key) != b.get(key)]
            differences.append(f"request {i + 1} differs in {fields or ['other fields']}")
    if differences:
        raise ValueError(", ".join(differences))
    check(len(l_tls) == len(r_tls), "different number of TLS connections")
    delta = []
    for i, (a, b) in enumerate(zip(l_tls, r_tls), 1):
        changes = sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k))
        if changes:
            permutation = changes == ["extensions"] and sorted(a["extensions"]) == sorted(b["extensions"])
            delta.append(dict(connection=i, fields=changes, macos=sha(canonical(a)),
                              linux=sha(canonical(b)), extension_permutation_only=permutation))
    return dict(scenario=mac["scenario"], states=mac["states"], requests=len(left),
                full_inventory=inventory, physical_evidence=proof,
                protocol_sha256=sha(canonical(left)), tls_differences=delta,
                macos_records_sha256=mac["records_sha256"], linux_records_sha256=linux["records_sha256"])


def check_linux_metadata(meta, mode):
    # The independent Go recorder predates the two-transport matrix and its
    # JSON decoder ignores new fields. Bind these before running that binary.
    check(meta["recorder"] == "backend/tools/codexgolden" and meta["tls_mode"] == mode
          and meta["codex_version"] == "codex-cli " + VERSION
          and meta["source_commit"] == RELEASE_SOURCE and meta["models_sha256"] == RELEASE_MODELS
          and meta["binary_sha256"] == LINUX_BINARY and meta["package_files_sha256"] == LINUX_PACKAGE,
          "wrong Linux reference or package")
    check(meta["strace_guard"] is True and meta["outbound_leaks"] in (None, [])
          and meta["scenarios"] == CASES, "Linux network guard or scenario receipt")
    check(not any(k.startswith(("candidate_", "gateway_", "rust_"))
                  or k in ("go_evidence_sha256", "source_build_receipt_sha256") for k in meta),
          "gateway or source-build evidence in direct capture")


def linux_report(recorder, directory, mode, work, start):
    output = work / (mode + ".json")
    metadata = (directory / "meta.json").read_bytes()
    meta = read_json(metadata)
    check_linux_metadata(meta, mode)
    check(sha((directory / "models.json").read_bytes()) == RELEASE_MODELS, "changed model catalog")
    check(sorted(p.name for p in directory.glob("*.jsonl")) == sorted(n + ".jsonl" for n in CASES),
          "unexpected Linux scenario files")
    timestamp = meta["recorded_at"]
    recorded = datetime.fromisoformat(timestamp.replace("Z", "+00:00"))
    check(recorded.tzinfo is not None and start <= int(recorded.timestamp()*1e9) <= time.time_ns(),
          "stale Linux direct reference")
    env = dict(PATH="/usr/bin:/bin", TMPDIR=str(work), GOMAXPROCS="1", FIXTURE_REFERENCE=str(directory.resolve()),
               FIXTURE_REPORT=str(output))
    if mode == MODES[0]:
        env["CODEXGOLDEN_CUSTOM_CA"] = "1"
    p = subprocess.run([str(recorder), "-test.run=^TestLinuxProjection$", "-test.v"],
                       env=env, cwd=work, stdin=subprocess.DEVNULL, timeout=180,
                       capture_output=True, check=False)
    CAPTURE["verify_tests"](p, [b"TestLinuxProjection"])
    report = read_json(output.read_bytes())
    check_mode(report, mode, "linux", "amd64")
    check(report["meta_sha256"] == sha(metadata), "Linux metadata changed")
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("revision", "run", "attempt", "sha256"):
        parser.add_argument("--" + name, required=True)
    for name in ("macos", "linux-custom", "linux-system", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--not-before-ns", required=True, type=int)
    args = parser.parse_args()
    check(sys.platform == "linux", "requires local Linux direct references")
    mac = check_mac(args.macos.read_bytes(), args, time.time_ns())
    results = []
    with tempfile.TemporaryDirectory() as temp:
        work = Path(temp).resolve()
        recorder = work / "recorder"
        subprocess.run(["bash", str(HERE / "build.sh"), str(recorder)], timeout=450,
                       env=dict(os.environ, GOPROXY="off", GOTOOLCHAIN="local"), check=True)
        for mode, report, directory in zip(MODES, mac["modes"], [args.linux_custom, args.linux_system]):
            linux = linux_report(recorder, directory, mode, work, args.not_before_ns)
            cases = []
            for m, l in zip(report["cases"], linux["cases"]):
                try:
                    cases.append(compare_case(m, l, mode))
                except (ValueError, KeyError, TypeError, RuntimeError) as exc:
                    raise RuntimeError(f"{mode}/{m['scenario']}: {exc}") from None
            results.append(dict(mode=mode, linux_meta_sha256=linux["meta_sha256"], cases=cases))
    receipt = dict(contract=1, run=args.run, attempt=args.attempt, revision=args.revision,
                   artifact_sha256=args.sha256, source=COMMIT, models_sha256=MODELS,
                   macos=mac["macos"], target=mac["target"], comparisons=results,
                   scope="direct_protocol_only", transport_review_required=True,
                   driver_review_required=any(c["full_inventory"]["driver_review_required"]
                                              for r in results for c in r["cases"]))
    with args.output.open("xb") as out:
        out.write(canonical(receipt) + b"\n")
    print("12 direct protocol comparisons completed. Review TLS and runtime deltas before promotion.")
    for result in results:
        for case in result["cases"]:
            for side, proof in case["physical_evidence"].items():
                if proof["mandatory_review"]:
                    print(result["mode"], case["scenario"], side, "physical review required",
                          len(proof["mandatory_review"]))
            traffic = case["full_inventory"]
            if traffic["driver_review_required"]:
                print(result["mode"], case["scenario"], "driver review required",
                      traffic["macos_count"], traffic["linux_count"], traffic["macos_minus_linux"])


if __name__ == "__main__":
    main()
