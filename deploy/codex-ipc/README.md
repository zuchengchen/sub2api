# 同机 IPC 访问隔离

适用于其他进程也使用网关系统用户的主机。此配置与上层手册的默认路径互斥，安装时以本页的目录、组、套接字路径及启动检查为准。

## 设计及限制

沿用两个进程的 sub2api 用户和主组。只给这两个 systemd 单元添加 SupplementaryGroups=sub2api-codex-ipc，禁止给登录身份、其他服务或账号数据库添加该组成员。systemd 启动的进程和未主动降权的后代都会继承附加组。请把两个单元的子进程一起视为受信任代码。若要求隔离同 UID 的所有进程信号、调试、共享资源或凭据，则需要额外的身份或内核级隔离。本设计只收紧直接路径访问及两单元中的可见性。

- /run/sub2api-codex-ipc 使用 root:sub2api-codex-ipc 0710。private 使用 sub2api:sub2api 0700，transport.sock 由 Rust 创建为 sub2api:sub2api 0600。父级为 root 所有，其他共 UID 服务无法穿过它。保留原有 SO_PEERCRED 和直接父目录检查。
- Rust 清空 RuntimeDirectory 列表，避免 systemd 改属主或在停止时清除目录。tmpfiles 仅负责建目录。保留 ProtectSystem=strict，只给 private 增加 ReadWritePaths。Rust 强制屏蔽 /etc/sub2api-codex。Go 在只读挂载下连接 Unix Socket 并读取策略。
- /etc/sub2api-codex 必须为 root:sub2api-codex-ipc 0750，rollout.json 必须为 root:sub2api-codex-ipc 0640，策略路径保持不变。禁止放宽 ACL、使用符号链接或其他硬链接。原 deploy/CODEX_TRANSPORT_CN.md 中策略目录创建命令与 publish_codex_policy 的组名均要从 sub2api 改为 sub2api-codex-ipc。切勿改变直接父目录 private 的属组或两个服务的主组。每次更新均保持同目录临时文件、fchown、fchmod、fsync、原子替换和目录同步。仅生成手册规定的 off、selected 或 all 格式，off 和 all 无其他字段。
- After=systemd-tmpfiles-setup.service 在正常开机时排序。两个单元单独启用，Rust 排在 Go 之前，Go 不硬依赖 Rust 存活。ExecStartPre 要求已设置的路径、组及目录权限完整，Rust 还要确认策略对自身不可见。ExecStartPost 最多等 10 秒查看套接字元数据。缺失套接字允许 Go 启动执行原有安全恢复，异常权限、错误组、错误路径、错误策略会使相应单元启动失败。该守卫只检查启动时状态，维护期仍需监控目录和配置变更，禁止热改访问权限。
- 必须核验有效单元及其原有 drop-in/EnvironmentFile，防止 User、Group、环境变量、路径遮蔽或其他设置冲突。不要输出整个 Environment 或环境文件。避免不同进程看到不同的父目录，正常运行中不可替换 tmpfiles 的目录或整个 /etc/sub2api-codex 目录。只原子替换策略文件。

## 不接触主机服务的检查

在本目录以普通用户执行。只在本目录创建隔离夹具，结束后清理。验证使用与仓库相同的 Rust 单元，主程序路径换为 /usr/bin/true，Go 使用最小模拟单元。systemd-analyze verify 不启动任何单元。systemd-tmpfiles 使用独立 --root 和 --dry-run。模拟元数据与策略仅为本地构造的常量。

```bash
bash verify-local.sh /home/czc/projects/working/sub2api/deploy
```

以上不能证明真实挂载、权限或服务可用。下文给出获准安装后的核验方法。

## 实施顺序

1. 备份现有单元、配置、服务状态和旧程序。核对 /usr/bin/python3 支持 -ISB 和 realpath(strict=True)，确认 /usr/local/libexec 及所有祖先目录由 root 控制，子路径均无未核实的对象、链接或继承 ACL。首次安装若有同名组、同名路径或另一个 transport.sock 监听者，先停下核对归属。绝不递归改属主、删除套接字或覆盖其他服务文件。
2. 仅首次新建无成员的系统组 sub2api-codex-ipc。先确认 GID 无冲突，没有用户以此为主组，也没有其他单元复用该组。保持 sub2api 的 NSS 组成员资格原样。不修改其他服务。将 tmpfiles.d 里的文件安装到 /etc/tmpfiles.d/，将本目录的两个单元增补配置分别安装到 /etc/systemd/system/ 相同子路径。将 sub2api-codex-ipc-check.py 安装到 /usr/local/libexec/。上述文件均 root:root 0644，目录 root:root 0755。以仓库的 Rust 单元为基础，Go 的 90-codex-ipc.conf 已包含 50-codex-transport.conf 中的策略路径。
3. 在任何单元启动前，先仅对这一个文件运行 systemd-tmpfiles --create /etc/tmpfiles.d/sub2api-codex-ipc.conf。创建策略目录，按上面的组要求原子发布 off 策略。先做下面的 excluded 检查。执行实际已安装单元的 systemd-analyze verify，daemon-reload 后核对有效设置。先启动 Rust，再做 included 检查。全部通过后才在受控窗口重启 Go。仅 daemon-reload 不会给已有进程增加新组。禁止给当前运行中的其他服务手工增补附加组。
4. 如果已有完整离线演练环境，先在其复测真实 systemd 命名空间与启动顺序。禁止在生产环境故意制造坏权限、停机、故障请求或异常策略。实际启动失败应保持 off，按回滚计划恢复一致的 Go、单元、drop-in 和配置，避免因错误策略导致 Go 请求失败。禁止通过 chmod 放宽窗口、临时关沙箱或删除策略文件恢复。已分流时仍按手册核对存量会话和未确认刷新，绝不清理 Redis。
5. 权限通过后仍需在管理端检查 /api/v1/admin/ops/workers/status 下 codex_transport 的 mode=off、healthy=true、target_version=protocol_version=0.177.3 和精确发布构建标识。元数据检查不会识别死套接字，须通过实际 Go 到 Rust 健康检查证明。核实两个单元开机独立启用，并在下一次正常重启后复核权限及健康。

## 安装后只读检查

以下命令用于安装后核验。使用获准的受限管理通道。两个 setpriv 进程均先放弃特权，执行已安装的 root 所有脚本。检查仅读元数据和策略，既不提交请求也不读取现有服务的凭据。excluded 和 included 均须返回 0。缺失路径、意外可读或权限不符均应停止扩量。

```bash
set -euo pipefail
script=/usr/local/libexec/sub2api-codex-ipc-check.py
gid=$(getent group sub2api-codex-ipc | cut -d: -f3)
[[ "$gid" =~ ^[1-9][0-9]*$ ]]
if [[ " $(id -G sub2api) " == *" $gid "* ]]; then
    echo 'unexpected persistent group membership' >&2
    exit 1
fi
sudo setpriv --reuid=sub2api --regid=sub2api --clear-groups --no-new-privs /usr/bin/python3 -ISB "$script" excluded
# Run the included probe only after Rust has started.
sudo setpriv --reuid=sub2api --regid=sub2api --groups="$gid" --no-new-privs /usr/bin/python3 -ISB "$script" included
systemctl show sub2api-codex.service sub2api.service -p User -p Group -p SupplementaryGroups -p RuntimeDirectory -p ReadWritePaths -p ReadOnlyPaths -p ProtectSystem -p InaccessiblePaths -p After -p ActiveState
for unit in sub2api-codex.service sub2api.service; do
    pid=$(systemctl show --value -p MainPID "$unit")
    [[ "$pid" =~ ^[1-9][0-9]*$ ]]
    awk -v g="$gid" '/^Groups:/ { for(i=2;i<=NF;i++) if($i==g) found=1 } END {exit !found}' "/proc/$pid/status"
done
```

若需对无附加组的其他服务验证，使用上面的 excluded 进程模拟相同 UID。不要更改或重启其他服务。安装后的真实结果与离线验证结果须分开记录。
