"""Disposable Actions VM only. Acquisition and loopback capture are separate steps."""
import argparse
import contextlib
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import tempfile
import time
import urllib.request

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("preflight", HERE / "preflight.py")
preflight = importlib.util.module_from_spec(spec)
spec.loader.exec_module(preflight)
TAG = "rust-v0.180.0"
ANNOTATION = "3faccb326e929ab5f813ba00237b1b598b3fc618"
COMMIT = "cc8ab2ea5654c15673ca3095fee461c88429a0c3"
API = "https://api.github.com/repos/openai/codex/"
MODELS = "46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb"
# Published archive and independent digest of the regular file manifest.
BUNDLES = {
    "arm64": ("aarch64-apple-darwin",
              "5f97f7d00c22de7823bfd2da5561a0f76c444749b7b0917fd6ffaa33831934b1",
              "5f3c1b62059aac47e41d1434bb8c08b905dc0bfcb0523cc72e443fbe539af234"),
    "x86_64": ("x86_64-apple-darwin",
               "e3f772f590c2faf3bfee44c96b3c24f6491cc5b142356a32a567110afede27de",
               "0fbaa31ac1a778a1bb0df4299fdd78343072930e1f585c4621c073c401de8aa1"),
}
MODES = ["custom_ca_rustls_h2", "system_roots_namespace"]
CASES = ["ws_initial", "ws_tool_loop", "http_fallback_tool_loop",
         "http_unauthorized_refresh", "ws_unauthorized_refresh", "ws_compaction"]


def check(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def verify_tests(result, expected):
    # Explicit binaries with -test.v and no selected subtests. Only anchored,
    # complete test records count. Never publish stderr on failure.
    check(result.returncode == 0 and result.stdout.endswith(b"PASS\n"), "recorder failed")
    lines = result.stdout.split(b"\n")
    check(len(lines) == 2 * len(expected) + 2 and lines[-2:] == [b"PASS", b""],
          "truncated or repeated test transcript")
    for index, name in enumerate(expected):
        check(lines[index * 2] == b"=== RUN   " + name and
              re.fullmatch(rb"--- PASS: " + name + rb" \([0-9]+\.[0-9]+s\)",
                           lines[index * 2 + 1]), "missing or failed test")


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def manifest(root, arch):
    paths = list(root.rglob("*"))
    check(all(not p.is_symlink() and (p.is_dir() or p.is_file()) for p in paths),
          "unexpected bundle entry")
    files = {p.relative_to(root).as_posix(): digest(p) for p in paths if p.is_file()}
    data = json.dumps(files, sort_keys=True, separators=(",", ":")).encode()
    target, _, expected = BUNDLES[arch]
    check(hashlib.sha256(data).hexdigest() == expected, "bundle manifest mismatch")
    metadata = json.loads((root / "codex-package.json").read_bytes())
    check(metadata["target"] == target and metadata["version"] == "0.180.0" and
          metadata["entrypoint"] == "bin/codex" and metadata["execServer"] == "bin/codex-exec-server", "package version or target mismatch")
    for entry in ["bin/codex", "bin/codex-code-mode-host", "bin/codex-exec-server", "codex-path/rg"]:
        check(os.access(root / entry, os.X_OK), "missing executable")
    return files


def get_json(path):
    with urllib.request.urlopen(API + path, timeout=30) as response:
        return json.load(response)


def download(url, path, expected):
    with urllib.request.urlopen(url, timeout=90) as response, path.open("xb") as out:
        check(response.geturl().startswith("https://"), "insecure redirect")
        for chunk in iter(lambda: response.read(1 << 20), b""):
            out.write(chunk)
    check(digest(path) == expected, "download digest mismatch")


def acquire(root):
    root.mkdir(mode=0o700)
    arch = platform.machine()
    target, expected, _ = BUNDLES[arch]
    ref = get_json(f"git/ref/tags/{TAG}")["object"]
    check(ref["sha"] == ANNOTATION and ref["type"] == "tag", "reference mismatch")
    annotated = get_json(f"git/tags/{ANNOTATION}")
    check(annotated["tag"] == TAG and annotated["object"]["sha"] == COMMIT and
          annotated["object"]["type"] == "commit", "commit mismatch")
    release = get_json(f"releases/tags/{TAG}")
    check(release["tag_name"] == TAG and not release["draft"] and not release["prerelease"],
          "invalid release")
    name = f"codex-package-{target}.tar.gz"
    asset, = [a for a in release["assets"] if a["name"] == name]
    url = f"https://github.com/openai/codex/releases/download/{TAG}/{name}"
    check(asset["digest"] == f"sha256:{expected}" and asset["browser_download_url"] == url,
          "release digest or asset mismatch")
    archive = root / "package.tar.gz"
    download(url, archive, expected)
    (root / "package").mkdir()
    subprocess.run(["/usr/bin/tar", "-xzf", str(archive), "-C", str(root / "package")],
                   check=True, timeout=90)
    manifest(root / "package", arch)
    download("https://raw.githubusercontent.com/openai/codex/" + COMMIT +
             "/codex-rs/models-manager/models.json", root / "models.json", MODELS)
    subprocess.run(["/bin/bash", str(HERE / "build.sh"), str(root / "recorder")],
                   check=True, timeout=450)
    print(f"Verified {name}, original source and models at {COMMIT}", flush=True)


def record(root, mode):
    with tempfile.TemporaryDirectory(dir=root) as work:
        d = Path(work)
        preflight.certificates(d)
        trust = contextlib.nullcontext()
        output = d / "summary.json"
        env = dict(PATH="/usr/bin:/bin:/usr/sbin:/sbin",
                   HOME=work, TMPDIR=work,
                   FIXTURE_MODELS=str(root / "models.json"), FIXTURE_DISPOSABLE_CI="1",
                   CODEXGOLDEN_CA=str(d / "ca.pem"),
                   CODEXGOLDEN_CERT=str(d / "leaf.pem"),
                   CODEXGOLDEN_KEY=str(d / "leaf.key"),
                   FIXTURE_REPORT=str(output))
        if mode == MODES[0]:
            env["CODEXGOLDEN_CUSTOM_CA"] = "1"
        else:
            trust = preflight.user_trust(d)
        with trust:
            result = subprocess.run(
                [str(root / "recorder"), "-test.v",
                 "-test.run=^(TestDirectStates|TestDirectContext|TestMacReference)$", "-test.timeout=11m"],
                cwd=d, env=env, stdin=subprocess.DEVNULL, capture_output=True, timeout=720,
                check=False)
        # Keep CLI output and rejection details inside this disposable VM.
        verify_tests(result, [b"TestDirectStates", b"TestMacReference", b"TestDirectContext"])
        report = json.loads(output.read_bytes())
        check(report["os"] == "darwin" and report["version"] == "0.180.0" and
              report["arch"] == {"arm64": "arm64", "x86_64": "amd64"}[platform.machine()] and
              report["models_sha256"] == MODELS and report["trust"] == mode and
              [row["scenario"] for row in report["cases"]] == CASES,
              "incomplete macOS report")
        report.update(local_ca_sha256=digest(d / "ca.pem"),
                      recorder_stdout_sha256=hashlib.sha256(result.stdout).hexdigest(),
                      recorder_stderr_sha256=hashlib.sha256(result.stderr).hexdigest())
        return report


def capture(root):
    arch = platform.machine()
    target, expected, _ = BUNDLES[arch]
    check(digest(root / "package.tar.gz") == expected and digest(root / "models.json") == MODELS,
          "stale package or models")
    files = manifest(root / "package", arch)
    preflight.check_network()
    report = dict(contract=1, source=COMMIT, tag=TAG, target=target,
                  release_sha256=expected, package=files, macos=platform.mac_ver()[0],
                  os_arch=arch, started_ns=time.time_ns(), modes=[],
                  revision=os.environ["GITHUB_SHA"], run=os.environ["GITHUB_RUN_ID"],
                  attempt=os.environ["GITHUB_RUN_ATTEMPT"],
                  recorder_sha256=digest(root / "recorder"))
    for mode in MODES:
        report["modes"].append(record(root, mode))
        print(f"{mode} completed: {len(CASES)} cases", flush=True)
    report["finished_ns"] = time.time_ns()
    check(manifest(root / "package", arch) == files, "package changed during capture")
    check(digest(root / "recorder") == report["recorder_sha256"] and
          digest(root / "models.json") == MODELS and digest(root / "package.tar.gz") == expected,
          "recording inputs changed")
    check(len({m["local_ca_sha256"] for m in report["modes"]}) == len(MODES),
          "shared CA across trust environments")
    with (root / "macos-reference.json").open("x") as stream:
        json.dump(report, stream, sort_keys=True)
    print("Reference SHA-256", digest(root / "macos-reference.json"))


def main():
    preflight.require_ci()
    parser = argparse.ArgumentParser()
    parser.add_argument("step", choices=["acquire", "prerequisite", "capture"])
    args = parser.parse_args()
    if args.step == "prerequisite":
        preflight.check_isolation_prerequisite()
        return
    root = Path(os.environ["RUNNER_TEMP"]).resolve() / "codex-reference"
    (acquire if args.step == "acquire" else capture)(root)


if __name__ == "__main__":
    main()
