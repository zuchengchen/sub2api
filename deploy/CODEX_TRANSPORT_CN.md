# 本机 Codex Rust 出站服务

本手册适用于 Linux 上同机运行的 `sub2api.service` 和 `sub2api-codex.service`。下列命令是发布和回滚步骤，不代表已通过验收。每次发布单独保存构件摘要、测试输出、退出状态、部署记录和脱敏观察结果。

## 运行边界

- Go 网关负责上游账号、凭据、用户权限、并发、配额、会话、连接池策略、业务恢复和结算。Rust 负责 HTTP、SSE、WS、代理和 TLS。Go 和 Rust 各自以 `sub2api:sub2api` 运行，通过同 UID 的 Unix Socket 通信。如主机上其他程序已共用这个 UID，先按[同机 IPC 访问隔离](codex-ipc/README.md)配置专用组、受限父目录和启动检查，替换下文默认权限及路径，检查通过后才能切流。
- systemd 创建 `/run/sub2api-codex`，权限为 `0700`。Rust 创建 `transport.sock`，权限为 `0600`。Rust 检查目录、所有者和对端 UID，拒绝覆盖正常监听的 Socket 或普通文件。没有对外监听端口，也不使用 systemd Socket 激活。
- Rust 单元独立启用。两个单元同时启动时，`Before=sub2api.service` 提供顺序，网关不依赖 Rust 启动成功。`Type=exec` 仅证明完成进程启动，实际可用性通过 IPC 健康检查确认。
- 可执行文件、单元和分流策略由 root 管理。Rust 单元通过 `InaccessiblePaths` 屏蔽网关数据目录、分流策略和指定的数据库、Redis 本地 Socket 目录。网关不向 Rust 下发数据库或 Redis 的连接配置和凭据，Rust 程序不访问这些服务。两项服务使用同一 UID，Rust 仍允许 IPv4 和 IPv6 出站，目录限制无法阻断 TCP 访问。保留 DNS、系统信任根、HTTPS 和按请求指定的代理。默认使用系统证书，禁止关闭证书校验、修改主机信任库或给生产单元配置测试回环模式。
- 默认 Rust 最多接纳 1024 个并发 IPC 任务，请求缓冲共用 512 MiB 预算。该预算不包含全部进程内存。`SUB2API_CODEX_RUST_MAX_INFLIGHT` 允许 1 到 8192，调整前先验证资源与延迟。SIGTERM 停止接收新连接，给存量任务最多 30 秒，单元停止上限为 40 秒。异常退出间隔 3 秒重启，60 秒最多启动 5 次。触发频率限制后应先检查故障和流量状态。

### 刷新令牌保护

启用网关 Redis 路由存储后，Go 在提交 Codex 刷新前使用 `codex:oauth:pending:v1` 记录令牌摘要和一次性随机标记。账号刷新和管理员导入共享同一检查，仅由 Go 网关读写该记录。正常确认后仅本次提交者能释放标记。进程中断、交付不明确或清理失败时保留标记，切换传输和重启服务都不能证明可以重试。

同一令牌仍被占用时，先核查账号的最新凭据和授权状态。无法核实时应重新授权取得新凭据。不要清空 Redis、删除标记或强制重试旧令牌。记录没有自动过期时间，最多 65,536 条。存储不可用、容量耗尽或出现 `codex_refresh_claim_cleanup_unconfirmed` 时暂停扩量并排查。旧版网关无法识别这项保护，回滚前应先核对未确认的刷新并暂停相关自动操作。

## 发布前隔离验证

在本次隔离工作树执行，使用独立配置、测试数据库和 Redis。禁止使用真实凭据，禁止用生产服务执行故障注入。仅在已核验仓库、标签、锁文件和工具链后构建。以下示例从项目根目录的 Bash 会话开始，`TAG` 由本次正式发布记录提供。准备 Go 1.27.5、Rust 1.97.1（含 rustfmt 和 clippy）、C 编译器、Node.js 24 和 pnpm 9.15.9。需要在离线构建前按锁文件备齐依赖。

```bash
set -euo pipefail
umask 077
: "${TAG:?set the verified immutable release tag}"
[[ "$TAG" =~ ^czc-v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[0-9]+$ ]]
test "$(git cat-file -t "refs/tags/$TAG")" = tag
commit=$(git rev-parse --verify "refs/tags/$TAG^{commit}")
[[ "$commit" =~ ^[0-9a-f]{40}$ ]]
test "$commit" = "$(git rev-parse HEAD)"
dirty=$(git status --porcelain)
test -z "$dirty"
test "$(backend/scripts/resolve-version.sh)" = 0.2.29.9
test "$(backend/scripts/resolve-release-url.sh)" = "https://github.com/zuchengchen/sub2api/releases/tag/$TAG"
pnpm --dir frontend install --frozen-lockfile
export SUB2API_CODEX_RUST_BUILD="$TAG@$commit"
CARGO_TARGET_DIR=$(mktemp -d)
export CARGO_TARGET_DIR
(
  cd backend/rust/codex-transport
  rustc -Vv
  cargo fmt --all -- --check
  cargo clippy --locked --workspace --all-targets -- -D warnings
  cargo test --locked --workspace --all-targets
  cargo build --locked --release
)
export SUB2API_CODEX_RUST_TEST_BIN="$CARGO_TARGET_DIR/release/codex-transport"
test "$("$SUB2API_CODEX_RUST_TEST_BIN" --version)" = "$SUB2API_CODEX_RUST_BUILD codex=0.177.3 ipc=1"
(
  cd backend
  go mod verify
  go test -count=1 -tags rustintegration -v ./internal/pkg/codextransport
)
test -z "$(git status --porcelain)"
pnpm --dir frontend run build
(
  cd backend
  CGO_ENABLED=0 go build -tags embed -ldflags="-s -w -X main.Version=$(./scripts/resolve-version.sh) -X main.ReleaseURL=$(./scripts/resolve-release-url.sh)" -trimpath -o bin/server ./cmd/server
)
sha256sum "$SUB2API_CODEX_RUST_TEST_BIN" backend/bin/server
backend/bin/server --version
```

Rust 构建标识是 `czc-vYYYY.MM.DD.N@完整40位小写提交摘要`。测试二进制必须传绝对路径。交叉测试使用独立的临时 Socket、回环 TLS 和合成请求。检查日志确认 HTTP/1.1、HTTP/2、WS、取消、代理和错误用例都有真实执行。仓库发布流程中的全部测试、同版 macOS 对照、性能对照、正式构件启动和回滚演练仍需另外完成。

## 控制文件

Go 单元通过 `50-codex-transport.conf` 设置 `SUB2API_CODEX_RUST_ROLLOUT_FILE=/etc/sub2api-codex/rollout.json`。未设置该环境变量时默认关闭，管理端也不会主动探测。设置后应始终保留有效的策略文件。路径不可用、权限不当、JSON 无效或容量不足会阻止相关请求，不能靠删除文件完成回滚。

| 模式 | 合成示例 | 对新分流决策的影响 |
| --- | --- | --- |
| 关闭 | `{"mode":"off"}` | 新会话及独立请求走原 Go 路径，仍可检查 Rust 健康 |
| 指定 | `{"mode":"selected","accounts":[101,202]}` | 只选中指定的合格上游账号，数组应非空且为互不重复的正整数 |
| 全量 | `{"mode":"all"}` | 全部合格上游账号进入 Rust 路径 |

策略文件上限 64 KiB。首次部署确认目标路径不存在异常文件或符号链接，已有配置和服务状态已备份。目录由 root 持有，服务组仅可读取和穿越。以下 Bash 函数将策略写入同目录临时文件，完成同步和权限设置后再原子替换。仅在 `selected` 模式从标准输入读取受限清单，每行一个上游账号 ID。勿将真实 ID、用户信息或凭据写入手册、命令行参数和日志。

```bash
sudo install -d -o root -g sub2api -m 0750 /etc/sub2api-codex
publish_codex_policy() {
  sudo python3 -I -c '
import grp, json, os, stat, sys, tempfile
base = "/etc/sub2api-codex"
gid = grp.getgrnam("sub2api").gr_gid
d = os.open(base, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
st = os.fstat(d)
if st.st_uid != 0 or st.st_gid != gid or stat.S_IMODE(st.st_mode) != 0o750:
    raise SystemExit("unexpected policy directory permissions")
mode = sys.argv[1]
obj = {"mode": mode}
if mode == "selected":
    raw = sys.stdin.buffer.read(65537)
    lines = raw.splitlines()
    if len(raw) > 65536 or not lines or any(not x.isdigit() or len(x) > 19 or x.startswith(b"0") for x in lines):
        raise SystemExit("invalid account list")
    ids = [int(x) for x in lines]
    if len(ids) != len(set(ids)) or max(ids) > 2**63 - 1:
        raise SystemExit("duplicate or out-of-range account")
    obj["accounts"] = ids
elif mode not in ("off","all"):
    raise SystemExit("invalid mode")
data = json.dumps(obj, separators=(",",":")).encode() + b"\n"
if len(data) > 65536:
    raise SystemExit("policy too large")
fd, path = tempfile.mkstemp(prefix=".policy-", dir=base)
try:
    with os.fdopen(fd, "wb") as f:
        f.write(data)
        f.flush()
        os.fchown(fd, 0, gid)
        os.fchmod(fd, 0o640)
        os.fsync(fd)
    os.replace(path, os.path.join(base, "rollout.json"))
    os.fsync(d)
finally:
    if os.path.exists(path):
        os.unlink(path)
    os.close(d)
' "$1"
}
publish_codex_policy off
```

策略更新只通过可信操作员执行，勿并发修改。Go 缓存策略约一秒。分流后，已固定传输的会话继续原路径，独立请求和新会话才采用新策略。切换模式时保持控制文件路径不变，不重启 Go。正常关闭按上述 `off` 模式操作，等待存量会话排空。不可把切换模式当成已迁移所有会话的证据。

Go 网关在现有 Redis 中使用独立的 `codex:route:v1:` 前缀。索引由策略路径、上游账号和隔离后的会话标识计算摘要，值只保存传输归属、协议分支和一次性投递标记。预留和投递时刷新 24 小时有效期，查询不延长有效期。切换和回滚时均不得清空这些记录。若 Redis 更换、回档、淘汰或丢失记录，应暂停扩量并核查存量会话，不能据此判定原请求尚未执行。

网关在账号调度前只读检查原始分组绑定。首次确认没有原绑定时，Redis 会在 `codex:migration:fresh:v1:` 下写入独立标记，按分组和会话摘要定位，有效期取账号绑定时限与一小时中的较大值。后续调度前观察到标记与主绑定均有效时，只延长独立标记的期限，调度器仍自行决定是否续期账号绑定。标记缺失、过期、值异常或仅有旧散列绑定时，不凭现有绑定重建标记。它只能阻止把新绑定误认为升级前的旧记录，不授予请求权限，也不让不同 API Key 共用路由。旧版分组级绑定本身没有记录 API Key，无法据此确认原始调用者。证据符合旧版迁移条件时保守保留 Go 传输，仍需通过现有用户和凭据归属校验。

已有会话首次从旧版进入时，网关仅在调度命中原账号且能核对显式会话身份时补记 Go 归属。已有路由始终优先。安全降级到 Go 的新会话继续使用已确定的 0.177.3 协议。若无法确认路由，检查现有 Redis 的连通性和脚本访问权限，待恢复后重试，禁止为绕过检查临时删除策略或改换文件路径。

## 安装与核验

先完成至少 60 分钟生产自然流量基线，记录时间、版本、资源、错误、延迟、分流、计费和调度。核对发布地址、磁盘、内存、代理、回滚条件和服务 UID。备份网关为 `/opt/sub2api/sub2api.bak.<tag>-<UTC时间戳>`，同时保护既有 Rust 构件、控制文件、systemd 单元、覆盖文件及启动状态。以下命令仅供已获授权并满足全部发布前提的首次安装。已有运行实例升级时应先关闭新分流并排空，避免覆盖正在运行的构件。

```bash
wait_codex_transport_socket() {
  local dir=/run/sub2api-codex deadline state
  sudo -v || return 1
  deadline=$((SECONDS + 30))
  while (( SECONDS < deadline )); do
    if timeout 2s systemctl is-active --quiet sub2api-codex.service &&
       state=$(sudo -n timeout 2s env LC_ALL=C stat -c "%a %U %G %F" -- "$dir" "$dir/transport.sock" 2>/dev/null) &&
       [[ "$state" == $'700 sub2api sub2api directory\n600 sub2api sub2api socket' ]]; then
      return 0
    fi
    sleep 0.25
  done
  printf '%s\n' "Codex service or private socket not ready. Check service state, type, owner and mode." >&2
  return 1
}

systemctl show sub2api.service -p User -p Group
test -d /usr/local/libexec || sudo install -d -o root -g root -m 0755 /usr/local/libexec
sudo install -o root -g root -m 0755 "$SUB2API_CODEX_RUST_TEST_BIN" /usr/local/libexec/sub2api-codex-transport
sudo install -o root -g root -m 0644 deploy/sub2api-codex.service /etc/systemd/system/sub2api-codex.service
test -d /etc/systemd/system/sub2api.service.d || sudo install -d -o root -g root -m 0755 /etc/systemd/system/sub2api.service.d
sudo install -o root -g root -m 0644 deploy/50-codex-transport.conf /etc/systemd/system/sub2api.service.d/50-codex-transport.conf
sudo systemd-analyze verify sub2api-codex.service sub2api.service
sudo systemctl daemon-reload
sudo systemctl enable --now sub2api-codex.service
wait_codex_transport_socket || exit 1
systemctl show sub2api-codex.service -p ActiveState -p SubState -p NRestarts -p MainPID
sudo stat -c "%a %U %G %F" /run/sub2api-codex /run/sub2api-codex/transport.sock /etc/sub2api-codex/rollout.json
/usr/local/libexec/sub2api-codex-transport --version
sha256sum /usr/local/libexec/sub2api-codex-transport
```

冷启动时 Rust 会先加载证书，再创建 Socket 并设置权限。`wait_codex_transport_socket` 给服务和文件状态设置 30 秒轮询窗口。超时后保持 `off` 并排查服务启动、证书加载和权限。等待通过后仍须核验 IPC 健康和构建标识。

确认目录、Socket 和控制文件分别为 `0700 sub2api:sub2api`、`0600 sub2api:sub2api` 和 `0640 root:sub2api`，核对构件标识及摘要。按仓库正式发布流程安装已验证的嵌入式 Go 构件，并在 `off` 模式启动网关。检查两个服务的 `/proc/<MainPID>/exe` 摘要与正式构件对应。首页和健康检查都应返回 200。安装版应为 `0.2.29.9`，管理员更新检查的 `current_release_url` 应精确指向本次 `https://github.com/zuchengchen/sub2api/releases/tag/<tag>`。

```bash
curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/
curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/health
/opt/sub2api/sub2api --version
```

通过已授权的管理端运维页面检查 `/api/v1/admin/ops/workers/status` 的 `codex_transport`。确认 `mode=off`、`healthy=true`、`target_version=protocol_version=0.177.3` 和精确的 `build`。核实进程和 IPC 权限、DNS、证书链及必要代理。管理端监控需已启用。缺失字段或没有请求样本时先排查，不能按 0 计入通过。

运维响应的 `codex_transport.confirmed` 分为 `http_unary`、`http_sse`、`http_via_ws`、`ws_ctx_pool` 和 `ws_passthrough`。它是本进程中已核对 Rust 路径、有效文本、终态和下游写出的成功次数下界。工具调用、预热、纯推理、辅助接口、超过 16 KiB 的终态、缺少有效用量或写入凭证的响应都不能依此确认。不得用这些计数计算完整成功率、证明某一指定账号的成功、确认客户端已阅读内容或替代账务记录。

## 本机故障与恢复

计划停止或升级前先执行 `publish_codex_policy off`，在管理端确认 `mode=off`。排空时分别核查以下两项。

1. 连续查看 `in_flight`、`active_http`、`active_ws` 和 `queued`，确认在途工作已结束。指标缺失、健康检查失败或单次采样为零都无法证明排空。
2. 通过已授权的只读方式核对 Redis 存量 Rust 路由和未确认刷新，只记录汇总数量。路由值 `r`、以 `s:` 开头的值和 `c` 都属于 Rust。即使此时没有活跃连接，存量会话仍可能续接。结合近期请求和续接情况确认受影响的会话已结束或可安全等待。仍需服务的会话继续保留原路径。未确认刷新按上文的保护流程处理，不清空路由或刷新标记。

确认排空后执行 `sudo systemctl stop sub2api-codex.service`，检查服务已停止且 Socket 已清理。使用新标签的构件及配套单元升级后，重新运行单元验证和 `sudo systemctl daemon-reload`，执行 `sudo systemctl start sub2api-codex.service`。复用上文定义的 `wait_codex_transport_socket`，等待失败时停止升级流程。重新检查进程摘要、版本、IPC 健康、构建标识和两项服务状态，保持关闭新分流直到分批验证开始。

只有明确未交付本机服务或上游连接前明确未发送的请求才能进入降级判断。新会话须有首轮证明并独占首次尝试，独立请求也须通过原有授权和重放检查。已经选定的协议在本次会话内保持一致。生产网关从 Redis 恢复路由，重启会断开进程内连接并重置本地计数。只有未接入 Redis 的独立录制等环境使用进程内路由表，容量为 65,536，空闲 24 小时到期。该表在进程退出后失效。

本机 Socket 不可用时，新请求从 250 毫秒退避开始，连续失败时逐次加倍，最多 4 秒。到期后先允许一个请求验证服务，成功后逐步把并发上限提高到 2、4、8，最后恢复正常。恢复期间获准提前降级的请求计入 `recovery_holds`。已有会话可继续原路尝试。管理端查询不会推进恢复。单个上游账号连接失败不触发本机全局退避。

## 分批切换与回滚

1. 选择一个近期有自然流量的合格上游账号。用 `publish_codex_policy selected < "$PRIVATE_IDS"` 写入仅限操作员读取的清单。
2. 核对分组、账号归属、续接、首次有效输出、HTTP 和 WS 业务完成、错误、资源、并发及结算。有明确 Rust 路由和实际成功证据后，再将清单扩大到约一半并重复核验。禁止在生产主动制造失败或重试。
3. 使用 `publish_codex_policy all` 开放所有合格账号。全量后连续观察至少 60 分钟，与切换前同口径对照。观察中断须重新取得完整窗口。自然样本不足时继续观察，罕见故障标明隔离证据。
4. 使用计数器增量，标记重启、流量变化和结算延迟。`rust_responses` 包含返回非成功状态的请求，`rust_writes` 记录确认写入的 WS 业务消息，两者都不能单独证明推理成功。结合最终错误和用量记录核验。检查 `active_http`、`active_ws`、`queued`、`resident_bytes`、`fd_count`、降级、阻止重放和恢复。`queued` 表示尚未完成 IPC 校验的已接纳连接，不是账号调度等待时间。
5. 发现异常立即暂停扩大。明确严重回归时优先执行 `publish_codex_policy off`，核实新请求回到 Go 并观察既有 Rust 会话。只允许有明确未发送证据的新会话或可独立请求安全降级。IPC 中断、进程退出、超时和客户端已收到输出均不得作为跨传输重放依据。授权码和刷新尤其不能重复提交。
6. 若需要完整回滚，先核查在途会话、存量路由和未确认刷新，暂停涉及未确认令牌的自动刷新。按已验证的应急方案恢复旧版正式网关、策略和服务配置，按上文确认排空后再停用本次新增的 Rust 单元。若存量请求的执行状态不明，保留上下文并提示重试，禁止自动重发。复核首页、健康接口、版本、发布链接和自然流量。保留脱敏证据，不修改历史交易。若需更改权限或信任边界，先停止相关操作并按发布流程处理。
