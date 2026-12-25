"""User-domain trust cleanup for the disposable macOS recorder only."""
import contextlib
import os
import platform
import secrets
import shlex
import subprocess
import sys

SEC = "/usr/bin/security"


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


@contextlib.contextmanager
def user_trust(p):
    """Use only the user domain and a private keychain. Never use the admin domain."""
    require_ci()
    keychain = str(p / "fixture.keychain-db")
    ca = str(p / "ca.pem")
    verify = [SEC, "verify-cert", "-L", "-n", "localhost", "-p", "ssl", "-c", str(p / "leaf.pem")]

    def negative_control(label):
        # Pair this with a successful explicit-anchor check. An unexpected
        # success, signal or usage error is not a valid negative control.
        if run(label, *verify, allow_failure=True).returncode != 1:
            raise RuntimeError(f"{label} failed")

    def check_absent():
        try:
            os.lstat(keychain)
        except FileNotFoundError:
            return
        raise RuntimeError("temporary keychain path is occupied")

    def search_list(label):
        result = run(label, SEC, "list-keychains", "-d", "user")
        return shlex.split(result.stdout.decode())

    def verify_restored():
        if search_list("restored keychains") != previous:
            raise RuntimeError("user keychain search list was not restored")

    run("explicit anchor check", *verify, "-r", ca)
    negative_control("negative control")
    previous = search_list("user keychains")
    check_absent()
    if not previous or keychain in previous:
        raise RuntimeError("cannot establish a fresh temporary keychain")
    secret = secrets.token_hex(24)
    # The caller owns a fresh private directory. Register undo operations before
    # commands that could time out after changing state. Each check runs even
    # if the recorder or a preceding cleanup step raises.
    with contextlib.ExitStack() as cleanup:
        cleanup.callback(negative_control, "cleanup negative control")
        cleanup.callback(run, "cleanup explicit anchor check", *verify, "-r", ca)
        cleanup.callback(check_absent)
        cleanup.callback(verify_restored)
        cleanup.callback(run, "delete temporary keychain", SEC, "delete-keychain", keychain)
        cleanup.callback(run, "restore keychains", SEC, "list-keychains", "-d", "user", "-s", *previous)
        run("temporary user keychain", SEC, "create-keychain", "-p", secret, keychain)
        run("unlock temporary keychain", SEC, "unlock-keychain", "-p", secret, keychain)
        run("select keychain", SEC, "list-keychains", "-d", "user", "-s", keychain, *previous)
        cleanup.callback(run, "remove user trust", SEC, "remove-trusted-cert", ca)
        run("user SSL trust", SEC, "add-trusted-cert", "-p", "ssl", "-r", "trustRoot",
            "-k", keychain, ca)
        run("positive control", *verify)
        yield
