"""Check only the current disposable macOS CI user's trust and loopback support."""
import contextlib
import os
import pathlib
import platform
import re
import secrets
import shlex
import socket
import subprocess
import sys
import tempfile

SEC = "/usr/bin/security"
SB = "/usr/bin/sandbox-exec"
OPENSSL = "/usr/bin/openssl"


def run(label, *args, allow_failure=False, **kw):
    try:
        result = subprocess.run(args, stdin=subprocess.DEVNULL, capture_output=True,
                                timeout=20, check=False, **kw)
    except subprocess.TimeoutExpired:
        raise RuntimeError(f"{label} timed out") from None
    if not allow_failure and result.returncode:
        raise RuntimeError(f"{label} returned {result.returncode}")
    return result


def require_ci():
    if not (os.environ.get("GITHUB_REPOSITORY") == "zuchengchen/sub2api" and
            os.environ.get("GITHUB_ACTIONS") == "true" and
            os.environ.get("FIXTURE_HOSTING") == "github-hosted" and
            os.environ.get("GITHUB_EVENT_NAME") == "push" and
            os.environ.get("GITHUB_REF") == "refs/heads/feature/codex-01800-macos-reference" and
            os.environ.get("RUNNER_OS") == "macOS" and
            os.environ.get("RUNNER_ARCH") == {"arm64": "ARM64", "x86_64": "X64"}.get(platform.machine()) and
            os.getuid() != 0 and sys.platform == "darwin" and platform.mac_ver()[0].startswith("15.")):
        raise RuntimeError("Requires the non-root user of a temporary macOS Actions VM")
    os.umask(0o077)


def packet_filter_status(result):
    """Recognize the status record only. Never log the host's counter output."""
    if result.returncode or not result.stdout.endswith(b"\n"):
        raise RuntimeError("packet filter status unavailable")
    lines = [line for line in result.stdout.splitlines() if line.startswith(b"Status:")]
    if len(lines) != 1:
        raise RuntimeError("ambiguous packet filter status")
    match = re.fullmatch(
        rb"Status:[ \t]+(Enabled|Disabled)"
        rb"(?: for [0-9]+ days? [0-9]{2}:[0-9]{2}:[0-9]{2})?"
        rb"(?:[ \t]+Debug:[ \t]+[A-Za-z0-9_-]+)?[ \t]*", lines[0])
    if not match:
        raise RuntimeError("unrecognized packet filter status")
    return match[1].decode("ascii")


def check_isolation_prerequisite():
    # No rule loading, enabling PF, trust updates, user creation or CLI.
    # A positive result only authorizes further analysis of this environment.
    require_ci()
    if os.environ.get("FIXTURE_VISIBILITY") != "public":
        raise RuntimeError("requires a public repository on a standard runner")
    status = packet_filter_status(run(
        "packet filter status", "/usr/bin/sudo", "-n", "--", "/sbin/pfctl",
        "-s", "info", env={"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C"}))
    print("network-prerequisite-v2 arch=" + platform.machine() +
          " pf=" + status + " capture=not_started", flush=True)
    if status != "Enabled":
        raise RuntimeError("cannot establish per-user filtering without enabling global PF")


def certificates(p):
    (p / "req.conf").write_text(f"""[req]
distinguished_name = dn
prompt = no
[dn]
CN = CI-{secrets.token_hex(10)}
[root]
basicConstraints = critical,CA:true,pathlen:0
keyUsage = critical,keyCertSign,cRLSign
subjectKeyIdentifier = hash
[server]
basicConstraints = critical,CA:false
keyUsage = critical,digitalSignature,keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = DNS:localhost,IP:127.0.0.1
""")
    cmd = [OPENSSL, "req", "-nodes", "-new", "-newkey", "rsa:2048",
           "-sha256", "-config", "req.conf"]
    run("test CA", *cmd, "-x509", "-days", "1", "-extensions", "root",
        "-out", "ca.pem", "-keyout", "ca.key", cwd=p)
    run("leaf request", *cmd, "-subj", "/CN=localhost", "-out", "leaf.req",
        "-keyout", "leaf.key", cwd=p)
    run("leaf signing", OPENSSL, "x509", "-req", "-in", "leaf.req", "-CA", "ca.pem",
        "-CAkey", "ca.key", "-CAcreateserial", "-sha256", "-days", "1",
        "-extfile", "req.conf", "-extensions", "server", "-out", "leaf.pem", cwd=p)
    (p / "ca.key").unlink()
    run("chain validation", OPENSSL, "verify", "-CAfile", "ca.pem", "leaf.pem", cwd=p)


@contextlib.contextmanager
def user_trust(p):
    """Use only the user domain and a private keychain. Never use the admin domain."""
    require_ci()
    keychain = str(p / "fixture.keychain-db")
    ca = str(p / "ca.pem")
    verify = [SEC, "verify-cert", "-L", "-n", "localhost", "-p", "ssl", "-c", str(p / "leaf.pem")]
    run("explicit anchor check", *verify, "-r", ca)
    if run("negative control", *verify, allow_failure=True).returncode == 0:
        raise RuntimeError("fresh leaf was already trusted")
    previous = shlex.split(run("user keychains", SEC, "list-keychains", "-d", "user").stdout.decode())
    if not previous:
        raise RuntimeError("cannot snapshot user search list")
    secret = secrets.token_hex(24)
    run("temporary user keychain", SEC, "create-keychain", "-p", secret, keychain)
    try:
        run("unlock temporary keychain", SEC, "unlock-keychain", "-p", secret, keychain)
        run("select keychain", SEC, "list-keychains", "-d", "user", "-s", keychain, *previous)
        run("user SSL trust", SEC, "add-trusted-cert", "-p", "ssl", "-r", "trustRoot",
            "-k", keychain, ca)
        try:
            run("positive control", *verify)
            yield
        finally:
            run("remove user trust", SEC, "remove-trusted-cert", ca)
    finally:
        run("restore keychains", SEC, "list-keychains", "-d", "user", "-s", *previous)
        run("delete temporary keychain", SEC, "delete-keychain", keychain)
    restored = shlex.split(run("restored keychains", SEC, "list-keychains", "-d", "user").stdout.decode())
    if restored != previous:
        raise RuntimeError("user keychain search list was not restored")
    run("cleanup explicit anchor check", *verify, "-r", ca)
    if run("cleanup negative control", *verify, allow_failure=True).returncode == 0:
        raise RuntimeError("temporary CA remains trusted")


def loopback_profile(ports):
    return """(version 1)
(allow default)
(deny network-outbound)
(allow network-outbound (remote unix-socket))
""" + "".join(f'(allow network-outbound (remote ip "localhost:{port}"))\n' for port in ports)


def sandbox_failure(result):
    # Only export fixed categories. Never echo stderr, profiles or paths.
    if result.returncode == 0:
        return "ok"
    if b"sandbox_apply: Operation not permitted" in result.stderr:
        return "apply_not_permitted"
    if b"sandbox_compile" in result.stderr:
        return "profile_compile_failed"
    return "other"


def diagnose_nested_failure(profile, inner, nested, port):
    # Each control runs under its own original profile. None can authorize capture.
    print(f"nested={sandbox_failure(nested)}", flush=True)
    for name, args in (("outer", (SB, "-p", profile, "/usr/bin/true")), ("inner", inner)):
        result = run(name, *args, allow_failure=True)
        print(f"standalone_{name}_exit={result.returncode} category={sandbox_failure(result)}", flush=True)
    denied = run("inner network control", *inner[:-1], sys.executable, "-I", "-S", "-c", """
import errno, socket, sys
with socket.socket() as sock:
    sock.settimeout(1)
    if sock.connect_ex(("127.0.0.1", int(sys.argv[1]))) in (errno.EPERM, errno.EACCES):
        print("denied")
""", str(port), allow_failure=True)
    confirmed = denied.returncode == 0 and denied.stdout == b"denied\n"
    print(f"standalone_inner_denial_confirmed={confirmed}", flush=True)


def check_network():
    with socket.socket() as allowed, socket.socket() as denied:
        for sock in [allowed, denied]:
            sock.bind(("127.0.0.1", 0))
            sock.listen()
            sock.settimeout(2)
        profile = loopback_profile([allowed.getsockname()[1]])
        run("network control", SB, "-p", profile, sys.executable, "-I", "-c", """
import socket, sys, errno
for port, expected in zip(sys.argv[1:], [0, errno.EPERM]):
    with socket.socket() as s:
        s.settimeout(1)
        rc = s.connect_ex(("127.0.0.1",int(port)))
        if rc != expected and not (expected and rc == errno.EACCES):
            raise SystemExit(10 + int(bool(expected)))
""", str(allowed.getsockname()[1]), str(denied.getsockname()[1]))
        allowed.accept()[0].close()
        inner = (SB, "-p", "(version 1)(allow default)(deny network*)", "/usr/bin/true")
        nested = run("nested tool support", SB, "-p", profile, *inner, allow_failure=True)
        print(f"loopback=pass second_port=denied nested_tool_sandbox_exit={nested.returncode}", flush=True)
        if nested.returncode:
            try:
                diagnose_nested_failure(profile, inner, nested, allowed.getsockname()[1])
            except (OSError, RuntimeError):
                print("standalone_controls_incomplete", flush=True)
            raise RuntimeError("macOS disallowed the nested tool sandbox")


def main():
    require_ci()
    print(f"macOS={platform.mac_ver()[0]} arch={platform.machine()}", flush=True)
    failures = []
    try:
        check_network()
    except (RuntimeError, OSError) as exc:
        failures.append(str(exc))
    try:
        with tempfile.TemporaryDirectory() as td:
            p = pathlib.Path(td)
            certificates(p)
            with user_trust(p):
                print("user SSL trust positive and negative controls passed", flush=True)
            print("user SSL trust removed", flush=True)
    except (RuntimeError, OSError) as exc:
        failures.append(str(exc))
    if failures:
        sys.exit(", ".join(failures))


if __name__ == "__main__":
    main()
