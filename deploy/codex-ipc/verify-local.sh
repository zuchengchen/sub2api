#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ $EUID != 0 ]] || { echo 'use an unprivileged user' >&2; exit 1; }
base=$(cd -- "$(dirname -- "$0")" && pwd)
source_dir=${1:?path to the repository deploy directory}
fixture=$(mktemp -d "$base/.fixtures.XXXXXXXX")
trap 'rm -rf -- "$fixture"' EXIT
mkdir -p "$fixture"/{etc,run,units}
printf 'root:x:0:0::/:/bin/false\nsub2api:x:54101:54101::/:/bin/false\n' >"$fixture/etc/passwd"
printf 'root:x:0:\nsub2api:x:54101:\nsub2api-codex-ipc:x:54102:\n' >"$fixture/etc/group"
systemd-tmpfiles --root="$fixture" --dry-run --create "$base/tmpfiles.d/sub2api-codex-ipc.conf"
cp -R "$base"/systemd/*.service.d "$fixture/units/"
sed 's|^ExecStart=/usr/local/libexec/sub2api-codex-transport$|ExecStart=/usr/bin/true|' "$source_dir/sub2api-codex.service" >"$fixture/units/sub2api-codex.service"
cp "$source_dir/50-codex-transport.conf" "$fixture/units/sub2api.service.d/"
printf '[Service]\nUser=sub2api\nGroup=sub2api\nExecStart=/usr/bin/true\n' >"$fixture/units/sub2api.service"
printf '[Service]\nType=oneshot\nExecStart=/usr/bin/true\n' >"$fixture/units/systemd-tmpfiles-setup.service"
for target in sysinit basic network shutdown; do
    printf '[Unit]\nDefaultDependencies=no\n' >"$fixture/units/$target.target"
done
SYSTEMD_UNIT_PATH="$fixture/units" systemd-analyze --recursive-errors=yes verify "$fixture/units/sub2api-codex.service" "$fixture/units/sub2api.service"
# Only synthetic files and metadata. No real service users, policy, or IPC.
cd "$base"
/usr/bin/python3 -ISB - "$fixture" <<'PY'
import os, runpy, stat, sys, types
v = runpy.run_path("sub2api-codex-ipc-check.py")
def rejected(func, *args):
    try:
        func(*args)
    except (SystemExit, OSError, ValueError):
        return
    raise RuntimeError("invalid fixture accepted")
s = types.SimpleNamespace(st_mode=stat.S_IFDIR|0o710, st_uid=0, st_gid=54102, st_nlink=2)
v["check_meta"](s, stat.S_IFDIR, 0, 54102, 0o710, "gate")
for mode in (0o711, 0o770, 0o750, 0o755, 0o1710):
    s.st_mode = stat.S_IFDIR | mode
    rejected(v["check_meta"], s, stat.S_IFDIR, 0, 54102, 0o710, "gate")
s.st_mode = stat.S_IFLNK | 0o710
rejected(v["check_meta"], s, stat.S_IFDIR, 0, 54102, 0o710, "gate")
for raw in (b'{"mode":"off"}', b'{"mode":"all"}', b'{"mode":"selected","accounts":[1,2]}'):
    v["valid_policy"](raw)
for raw in (b'', b'{"mode":"off","mode":"all"}', b'{"mode":"selected","accounts":[]}',
            b'{"mode":"selected","accounts":[true]}', b'{"mode":"selected","accounts":[1,1]}',
            b'{"mode":"selected","accounts":[9223372036854775808]}', b'{"mode":"bad"}',
            b'{"mode":"all","extra":1}', b' ' * 65537):
    rejected(v["valid_policy"], raw)
dummy = sys.argv[1]+"/execute-only"
os.mkdir(dummy, mode=0o100)
v["check_path"](dummy, stat.S_IFDIR, os.geteuid(), os.getegid(), 0o100)
os.chmod(dummy, 0o700)
print("PASS synthetic units, tmpfiles dry-run, metadata and policy fixtures")
PY
