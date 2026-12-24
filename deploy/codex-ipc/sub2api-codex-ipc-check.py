"""Fail closed at startup. Run as the service identity. No writes or network requests."""
import errno
import grp
import json
import os
import pwd
import stat
import sys
import time

GROUP = "sub2api-codex-ipc"
BASE = "/run/" + GROUP
LEAF = BASE + "/private"
SOCK = LEAF + "/transport.sock"
CONF = "/etc/sub2api-codex"
POLICY = CONF + "/rollout.json"


def require(ok, label):
    if not ok:
        raise SystemExit("codex ipc guard failed: " + label)


def check_meta(st, kind, uid, gid, mode, label):
    require(stat.S_IFMT(st.st_mode) == kind and stat.S_IMODE(st.st_mode) == mode
            and st.st_uid == uid and st.st_gid == gid
            and (kind == stat.S_IFDIR or st.st_nlink == 1), label)


def check_path(path, kind, uid, gid, mode):
    check_meta(os.lstat(path), kind, uid, gid, mode, path)
    if kind == stat.S_IFDIR:
        require(os.path.realpath(path, strict=True) == path, "non-canonical directory")
    require(not {"system.posix_acl_access", "system.posix_acl_default"}.intersection(
        os.listxattr(path, follow_symlinks=False)), "extended ACL")


def denied(path):
    try:
        os.lstat(path)
    except OSError as error:
        require(error.errno == errno.EACCES, "expected EACCES")
        return
    require(False, "path unexpectedly accessible")


def valid_policy(raw):
    def unique(items):
        result = dict(items)
        require(len(result) == len(items), "duplicate key")
        return result
    require(0 < len(raw) <= 65536, "policy length")
    obj = json.loads(raw.decode("utf-8"), object_pairs_hook=unique)
    require(type(obj) is dict, "policy shape")
    if obj.get("mode") in ("off", "all"):
        require(set(obj) == {"mode"}, "unexpected policy fields")
        return
    require(obj.get("mode") == "selected" and set(obj) == {"mode", "accounts"},
            "policy mode")
    ids = obj["accounts"]
    require(type(ids) is list and ids and all(type(x) is int and 0 < x < 2**63 for x in ids)
            and len(ids) == len(set(ids)), "policy accounts")


def check_policy(gid):
    check_path(CONF, stat.S_IFDIR, 0, gid, 0o750)
    check_path(POLICY, stat.S_IFREG, 0, gid, 0o640)
    fd = os.open(POLICY, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC)
    with os.fdopen(fd, "rb") as f:
        check_meta(os.fstat(fd), stat.S_IFREG, 0, gid, 0o640, "opened policy")
        valid_policy(f.read(65537))


def check_socket(uid, gid, role):
    deadline = time.monotonic() + (10 if role == "bound" else 0)
    while True:
        try:
            st = os.lstat(SOCK)
        except FileNotFoundError:
            if role in ("gateway", "rust"):
                return
            st = None
        if st is not None:
            if stat.S_ISSOCK(st.st_mode) and stat.S_IMODE(st.st_mode) == 0o700 and role == "bound":
                pass  # bind(2) precedes chmod(0600)
            else:
                check_path(SOCK, stat.S_IFSOCK, uid, gid, 0o600)
                return
        require(time.monotonic() < deadline, "socket metadata timeout")
        time.sleep(0.05)


def main(role):
    require(role in ("gateway", "rust", "bound", "excluded", "included"), "role")
    uid = pwd.getpwnam("sub2api").pw_uid
    gid = grp.getgrnam("sub2api").gr_gid
    gate = grp.getgrnam(GROUP)
    require(uid != 0 and gid != 0 and os.geteuid() == uid and os.getegid() == gid, "service identity")
    require(gate.gr_gid not in (gid, 0) and not gate.gr_mem
            and gate.gr_gid not in os.getgrouplist("sub2api", gid), "non-private group")
    if role == "excluded":
        require(gate.gr_gid not in os.getgroups(), "unexpected membership")
        denied(LEAF)
        denied(POLICY)
        return
    require(gate.gr_gid in os.getgroups(), "missing instance group")
    if role != "included":
        require(os.environ.get("SUB2API_CODEX_RUST_SOCKET") == SOCK, "overridden socket")
    check_path(BASE, stat.S_IFDIR, 0, gate.gr_gid, 0o710)
    check_path(LEAF, stat.S_IFDIR, uid, gid, 0o700)
    if role in ("rust", "bound"):
        denied(POLICY)
        require(os.access(LEAF, os.W_OK | os.X_OK), "unwritable private directory")
    else:
        if role == "gateway":
            require(os.environ.get("SUB2API_CODEX_RUST_ROLLOUT_FILE") == POLICY, "overridden policy")
        check_policy(gate.gr_gid)
    check_socket(uid, gid, role)


if __name__ == "__main__":
    try:
        require(len(sys.argv) == 2, "argument count")
        main(sys.argv[1])
    except Exception as error:
        raise SystemExit("codex ipc guard failed: " + type(error).__name__) from None
