# 普通 Codex OAuth 出站 0.180.0 运维核对

**0.2.29.12 按维护者决定先发布，真实 macOS 和完整网关对照仍待验收。** 本机网关运行在 Linux 上。当前设备模板仍包含 Ubuntu，真实 Mac 的系统、架构、终端、TLS 和连接行为须从同版官方 CLI 录制中核实。禁止把 Linux 的版本头、交叉编译结果或工作流推送记录当作 Mac 运行证据。

## 核对版本和实际传输

1. 管理端设置接口的 `openai_codex_oauth_pinned_version` 是普通 OAuth 的固定出站版本，本版值为 `0.180.0`。手动值 `openai_codex_client_version`、已同步值 `openai_codex_client_version_synced` 和自动同步开关保留供兼容及回滚。修改这些值不会单独提升固定协议版本，也不会调整入站准入规则。
2. 使用已获授权的管理端，在启用监控时查看 `GET /api/v1/admin/ops/workers/status` 返回的 `codex_transport`。记录进程、时间、`mode`、`selected_accounts`、`target_version`、`protocol_version`、`healthy` 与 `build`。目标值来自网关，协议版本来自 Rust 服务健康响应。未能获取健康响应时，实际协议记为未确认。
3. 按同一进程、同一时间窗计算 `http` 和 `ws` 下 `go_attempts`、`rust_attempts`、`rust_responses`、`transport_errors` 的增量。结合写入、业务终态与脱敏使用记录判断成功。`confirmed` 仅统计满足严格条件的 Rust 业务写出，是保守下界。进程重启后重新取基线，尝试次数、握手次数与最终用户请求数分别统计。

## 资格和路由

网关先核验提供凭据的 OpenAI OAuth 账号及其客户端注册，再选择传输。允许默认或官方客户端 ID，排除其他注册、托管连接、个人令牌、Agent Identity、SIWC 以及交由插件处理的请求。普通 API Key、其他平台和非目标凭据沿用原规则。请求头声明的版本、客户端家族和 TLS 配置都不能授予资格。

Go 继续负责认证、权限、账号调度、并发、计费、代理选择与会话隔离。符合条件的 Go 和 Rust 请求使用同一版本规则。Rust 经私有 Unix Socket 处理选中请求的网络传输。`SUB2API_CODEX_RUST_ROLLOUT_FILE` 指向原策略，`SUB2API_CODEX_RUST_SOCKET` 指向配套服务。检查时沿用原路径和权限，不复制文件内容到工单。

- 未配置策略文件时默认关闭 Rust。已配置文件可用 `off`、`selected` 或 `all`。`selected` 只作用于指定账号。已有会话应核实存量绑定，不能按当前模式倒推实际传输。文件无效或会话容量不足时，相关决策会返回错误，禁止借故静默改道。
- 会话身份按上游身份、站点 API Key 和会话隔离，增加正式版命名空间。传输归属另按策略、账号和隔离后的会话绑定。重连、续接与复用要检查原归属。保留旧配置、身份种子、已有绑定和连接池限制，不清空 Redis。
- 默认 Codex 专用 HTTP/1.1、HTTP/2 和 Rust HTTP 在最终发包时协商 `Accept-Encoding: zstd,gzip`。显式关闭专用指纹并走通用 HTTP 栈时，另查该栈实际协商。WS 升级和 Live 旁路连接不追加这个 HTTP 默认头。请求体的 `Content-Encoding`、响应解压与 WS 压缩分别核对。

| 路径 | 确认条件和传输 | 出错时如何判断 |
| --- | --- | --- |
| 模型清单、启动读取、管理端探测 | 普通 OAuth 的 `GET /codex/models` 固定 `client_version`、版本头与 UA 版本。启动阶段可尚无产品后缀。按凭据账号的模型读取计划走 Go 或 Rust，检查缓存归属。管理端模型读取沿用独立重试策略。 | 区分缓存命中、后台刷新和真实请求。公共模型能力注册表与 API Key 上游沿用原路径。 |
| Responses、SSE、工具循环、上下文压缩 | 依据会话归属走 Go 或 Rust。核对客户端家族、模型、工具、输入、会话及线程、`client_metadata.originator` 和压缩前后的语义。已有图片、搜索和业务探测沿用原端点和权限。 | 区分上游 HTTP 与客户端入口。HTTP 入口也可能通过 WS 执行。流中断、部分写入或存在执行证据时禁止按全新首轮重发。 |
| 原生 WS 透传、连接池和预连 | 检查实际握手、预热、首轮及续接。受限预连须显式启用并核实分组仅有一个账号，并核查账号资格、权限、模型、配额和并发。新版本 exec 握手只提供线索，首帧仍完整审核。旧 `0.177.3` 预连保留原 Rust 路由条件。 | 已有粘性或持久路由、归属不明时按首帧准入规则处理。0.180.0 同一实例内只允许一个相同会话的待审核连接。启用共享会话存储时，跨进程用原路由键原子预留，已有记录不覆盖也不续期。重连、补池、预连不能取得全新业务首发的回退权。 |
| 授权码、刷新和导入 | `POST /oauth/token` 分别校验端点、授权类型、官方客户端 ID 和凭据归属。授权码用表单，省略产品 UA 与 originator。刷新使用 JSON 和刷新原因。新登录或已核准导入没有已绑定的账号 ID，只有全量策略可选 Rust。 | 按代理与授权快照隔离。若授权码或刷新可能已送达，保留未决状态并核实凭据，禁止重复提交。 |
| 用量和额度 | 再次核验当前账号与原凭据所有者。`GET /wham/usage`、`GET /wham/rate-limit-reset-credits` 可走 Go 或 Rust。`POST /wham/rate-limit-reset-credits/consume` 保持 Go，保留兑换请求 ID。 | 读失败与兑换结果不明分开处理。共享客户端的网页隐私查询不因共用连接工厂获得资格。 |
| 输入 token 计数 | 两个兼容入口转到平台端 `/v1/responses/input_tokens`。普通 OAuth 请求如带 UA，按账号生成 0.180.0 身份。保留语言和原端点省略项，沿用实际传输决策。 | 这是网关提供的扩展接口。单独检查账号与插件归属，不向平台端追加 ChatGPT 会话或版本头。 |
| Live / Realtime | `POST /codex/realtime/calls` 走业务 HTTP。旁路 WS 按创建时的账号、会话快照和路由连接，禁用 WS 压缩。 | 创建结果不完整或可能已执行时停止重放。旧通话沿用原旁路地址，禁止用新端点覆盖。 |

升级前保持分流文件路径和账号范围不变，检查插件接管与 Rust 分流是否重叠。用状态聚合核对所有尚未关闭的 Live 通话。Redis 保存时间会比通话到期时间长，不能仅按到期时间剔除。旧版本仍有未关闭记录时等待自然结束，避免创建请求与旁路 WS 跨版本。禁止解密通话记录用于统计或清除映射。核查设备传输回滚开关 `SUB2API_CODEX_DEVICE_CLIENT_DISABLED`，启用时授权刷新使用旧客户端，需单列实际生效范围。

本表省略部分 URL 的 `/backend-api` 前缀。请求沿用凭据所属链路的代理与信任策略，检查代理错误时同时核对真实目标和配置来源。测试专用 Socket 与生产 Socket 必须隔离。

**Rust 到 Go 的回退与 WS 到 HTTP 的恢复分开判断。** 前者要求上下文有效、路由有效且能确认发送前失败。独立读取按独立计划处理，业务请求还须确认全新首轮、首次发送权及原绑定未被并发占用。上游明确返回的握手状态交给原状态处理，不能当作本机服务不可用。排查时对照 `fallbacks`、`blocked_replays`、`socket_unavailable`、`recovery_holds`、`stream_errors` 和 `recoveries`。不要根据 403 次数扩大 Rust 分流或修改账号调度。

本地实现可查[凭据资格](../backend/internal/service/codex_rust_transport.go)、[传输策略和回退](../backend/internal/pkg/codextransport/policy.go)、[辅助请求](../backend/internal/repository/codex_auxiliary_rust.go)、[设备传输](../backend/internal/repository/codex_device_transport.go)与[运维指标](../backend/internal/pkg/codextransport/stats.go)。

## 同一轮工具调用的 HTTP 连接

0.180.0 的 Responses 流在系统信任、原生 HTTP/1.1 下可以尝试复用同一轮的空闲连接。每次发送仍独立鉴权、分配账号、检查额度并选择原有传输。只有已核对的用户、API Key、分组、账号、上游身份、凭据版本、代理、模型、设备配置、会话、线程、轮次和目标完全匹配才可取用。原始和映射后的标识都参与检查。仅有提示词、路由令牌或请求 ID 时继续使用独占连接。不要输出内部隔离键。

- 归还前检查上游 200、明确的 `response.completed`、成功送出终态、无取消、未压缩的 SSE 和完整响应结束。工具输出可作为成功终态，独立的 Rust 文本成功计数仍只统计可确认的文本。401、截断、失败、响应不明确或自定义信任时不归还。发送后结果不明禁止重放。
- 收到明确且未执行的 401 后，重新读取凭据和刷新后的每次尝试都使用独立连接。即使凭据值没有变化，也要重新核验账号和传输。若写入后未能确认结果，停止本次恢复，禁止重发或改用其他账号。
- 对有明确轮次的请求，错误响应里的输出、工具调用或用量字段可以阻止重放。仅凭字段存在无法扣费。结算只采用通过原有校验的上游用量，缺失或不可信时不新增估算。流式裸错误后若有业务终态，以终态为准。仅有裸错误且正常读到流末尾时，按错误类别更新一次账号状态。
- Go 与 Rust 的业务池各自最多保留 128 条空闲连接，同一隔离键仅保留一条，闲置 30 秒后不可复用。并发请求不会共用正在处理的连接。终止块或本机 IPC 结束标识可在后台检查最多 100 毫秒，用户侧不等待该检查。业务连接不会进入辅助池。
- Rust 在合格的本机 IPC 请求中接收版本化的私有隔离键。转发完整响应后发送空 `F` 并关闭写半边。Go 仅在业务成功且已确认本机响应完整时返回空 `K` 并关闭连接。Rust 等待该确认最多两秒。确认失败就丢弃该连接，不改变已完成的业务结果。确认帧只存在于本机 Unix 套接字。
- 复核 `http_fallback_tool_loop` 应逐条对照两次 POST 的连接与请求序号。系统信任和自定义 CA 分开检查。复核 `http_unauthorized_refresh` 要核实所有 401 都未复用，并保留凭据更换的实际顺序。平台信任有差异时保留原记录，单独调查。

## 官方源码差异

### 从 0.177.3 到正式版 0.180.0

- `core/src/responses_metadata.rs` 为 HTTP 和 WS 的创建请求加入 `client_metadata.originator`。内部采样请求及前序响应标识只在有依据的提供方请求体中出现，不填入兼容头。WS 的 `ws_request_header_oai_client_session` 还要求实际轮次、允许的 TLS 路由、按 URL 生成的 Host 和现有会话归属信息。不得凭空构造。
- `core/src/client/http_transport.rs` 增加轮次内 HTTP 客户端缓存。复用取决于前次完成、认证修订、连接设置、代理和信任等条件。macOS 命中缓存仍会等待代理与信任检查。网关专用 Go 业务连接、Rust 服务与辅助池需要各自记录实际连接数量和复用，不能直接宣称与 CLI 相同。
- `core/src/client.rs` 把临时 HTTP 回退和会话内停用 WS 分开。临时回退至少五分钟，尊重更晚的重试提示，下一次前台请求才重新评估。升级收到 426 时，本次会话继续使用 HTTP。网关原有调度、边缘拒绝退避及重放预算独立保留。
- 正式版的远程压缩沿 Responses 流执行，见 `core/src/compact_remote_v2.rs`。本地独立 `/responses/compact` 属兼容接口，单独测试。两版 `http-client/Cargo.toml` 都启用了 gzip 和 zstd。正式版锁定的 reqwest 0.12.28 使用 tower-http 0.6.8，后者在缺少 `Accept-Encoding` 时补入 `zstd,gzip`，即使存在 `Range` 也会补入。旧开发版在网关的历史例外继续保留。

### 从正式版到本地参考主线 c38deaad

以下为主线变化，留待单独评估。它们不进入本次正式版预期。

- `codex-api/src/responses_headers.rs` 增加单模型 `x-model-etag` 提示。全目录 `x-models-etag` 仍优先。`models-manager/src/manager.rs` 区分目录有效期和近期提供方数据。
- `codex-api/src/endpoint/realtime_call.rs` 增加本地语音 `/voice/connections`，旁路代码增加 `session.history`。保留正式版现有 Live 流程。
- `core/src/session/startup_prewarm.rs` 改变首轮取得连接时取消推测性采集的时机。WS 模块调整独占访问和错误与响应 ID 的关联。不能据此放宽正式版预热与终态对照。

## 复核来源和发布条件

[官方 0.180.0 发行包](https://github.com/openai/codex/releases/tag/rust-v0.180.0)对应标签对象 `3faccb326e929ab5f813ba00237b1b598b3fc618`。在含下列对象的隔离源码库中执行，只读取 Git 对象。三个提交的 `codex-rs/models-manager/models.json` 摘要均为 `46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb`，运行时目录仍须独立核对。

```bash
set -euo pipefail
old=58a34cdec07973026e933ce8ee6d436df11d22b9
release=cc8ab2ea5654c15673ca3095fee461c88429a0c3
reference=c38deaad741577294d6fc4769532ec6c3d07dc79
git rev-parse rust-v0.180.0 'rust-v0.180.0^{commit}'
git diff "$old" "$release" -- codex-rs/core/src codex-rs/http-client codex-rs/codex-api
git diff "$release" "$reference" -- codex-rs/core/src codex-rs/codex-api codex-rs/models-manager
git show "$release:codex-rs/models-manager/models.json" | sha256sum
```

1. 按[直连来源和跨平台核验](../backend/tools/codexgolden/macos/README.md)复核发行包、伴随程序和模型目录。使用专用分支 `origin/feature/codex-01800-macos-reference`，核对实际工作流运行 ID、尝试号、提交、系统版本和架构、产物摘要。缺少合格的真实 Mac 录制时，平台对照保持未通过。
2. 按[Linux 及网关验收](../backend/tools/codexgolden/README.md)使用隔离 HOME、合成授权和回环服务。系统信任及自定义 CA 各跑 `ws_initial`、`ws_tool_loop`、`http_fallback_tool_loop`、`http_unauthorized_refresh`、`ws_unauthorized_refresh`、`ws_compaction`。每组分别做 Mac 直连、Linux 直连和 Go、Rust 各自的透传与连接池。核对 12 项 Mac、12 项 Linux 和 48 项网关结果。逐请求比对预热、工具输出、刷新、回退、终态、TLS、ALPN、HTTP 帧和复用。每个候选都要有独立的实际传输证据。
3. [旧版历史样本](../backend/internal/pkg/codexwire/testdata/golden)中的 `0.163.0`、`0.164.0`、`0.166.0` 省略响应编码协商，与各自 HTTP 客户端依赖一致。它们只作历史回归。开发版本 `0.0.0` 保留既有非目标例外。授权码、额度读取、兑换及 Live 等未被核心场景覆盖的路径，另外记录源码依据、隔离故障测试和实测缺口。
4. 记录每轮命令、版本、构件摘要、开始及结束时间、退出码、缺失和失败项。生产只观察自然流量，保留脱敏统计。按[发布流程](../AGENTS.md)使用不可变标签部署，在发布说明中列明提前发布的例外和未通过项。上线前后各连续观察至少 60 分钟。分开统计握手拒绝、受影响请求、已恢复请求和最终失败，复核首字延迟、排队、并发、计费与恢复。出现明确严重回归时优先恢复同一已验证版本的网关、Rust 服务和原策略，保护在途请求和未决授权，复核健康与发布地址。
