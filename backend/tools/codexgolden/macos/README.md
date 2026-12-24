# Codex CLI 0.180.0 官方 macOS 与 Linux 直连对照

本目录用于本次两种信任环境、六个场景的 12 对直连比较。Mac 和 Linux 各产生 12 个独立场景结果。另按[网关验收说明](../README.md)完成 Go 和 Rust 各两种入口共 48 个候选场景。三组结果合计 72 项，直连对照不能替代候选、性能、计费、生产或回滚验收。只在隔离的回环模拟服务上使用合成输入和合成授权，不向真实账号发请求。

## 发行来源

固定[官方 0.180.0 发行版](https://github.com/openai/codex/releases/tag/rust-v0.180.0)。独立核实 Git 标签对象、指向的提交、发行 API 中的资产摘要和实际下载的文件。保留对应提交的 `codex-rs/models-manager/models.json`，使用完整平台包，避免只核对 CLI 主程序而遗漏伴随工具。

| 输入 | 固定标识或 SHA-256 |
| --- | --- |
| `rust-v0.180.0` 标签对象 | `3faccb326e929ab5f813ba00237b1b598b3fc618` |
| 源码提交 | `cc8ab2ea5654c15673ca3095fee461c88429a0c3` |
| 模型目录 | `46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb` |
| `codex-package-aarch64-apple-darwin.tar.gz` | `5f97f7d00c22de7823bfd2da5561a0f76c444749b7b0917fd6ffaa33831934b1` |
| `codex-package-x86_64-apple-darwin.tar.gz` | `e3f772f590c2faf3bfee44c96b3c24f6491cc5b142356a32a567110afede27de` |
| `codex-package-x86_64-unknown-linux-musl.tar.zst` | `dcc97abc0a36f577c9705f9906e3fdfb041561389dacf1e1ed18e3f09f0128a1` |

Mac 使用实际运行器架构对应的包。录制器核验包内全部常规文件、版本、目标、入口和伴随工具，记录器和比较器分别核对摘要。Linux 直连要求产品录制器生成的 `package_files_sha256`，绑定 `transport_matrix.go` 中六个运行文件的有序清单，包括 `bin/codex-exec-server`。该字段和整个压缩包的摘要分别核验。归档包、伴随程序、源码构建和旧样本不能混用。

## 专用测试分支

专用分支为 `origin/feature/codex-01800-macos-reference`，基线为 `335f7e2b3d119dd49b9ffc089469a129eba0153c`。初始录制提交为 `f8ab0bdc8d36bedc75ea1489919cca5af3de0299`。该提交相对基线仅增加五个文件。

- `.github/workflows/codex-macos-01800.yml`
- `backend/tools/codexgolden/mac_record_test.go`
- `backend/tools/codexgolden/macos/build.sh`
- `backend/tools/codexgolden/macos/capture.py`
- `backend/tools/codexgolden/macos/preflight.py`

工作流只接受指定仓库和分支的 push。要求 GitHub 托管的 macOS 15 临时非 root 运行器、仓库令牌只读、checkout 不持久化凭据。下载和录制分离。直接构建独立录制器，不加载网关。隔离 HOME 和合成身份。macOS 端通过 sandbox-exec 限定 CLI 只能访问本次回环模拟服务与本地拒绝代理，检查允许端口、拒绝端口和嵌套工具沙箱。

自定义 CA 仅传给测试 CLI。系统信任使用临时运行器的用户级临时钥匙串，验证显式证书链、添加前拒绝、添加后通过、清理后拒绝及搜索列表恢复。禁止修改主机或系统信任库、提权或切换验证方式绕开失败。

采样 ID 校验补充提交为 `040b5b10ff1fb98d142b2e468d70b242d2789679`，只修改 `normalize.go` 和 `normalize_semantics_test.go`。采样 ID 仅在 0.180.0 生成请求的内嵌元数据中按合法 UUIDv4 映射，保留重试关联、来源与用户内容。

启动请求校验提交为 `c2b16f6654268a1b296409df725867487abc89a9`。官方 CLI 在启动时向模拟上游读取一次 Statsig 配置，直接处理 401 的两个场景在刷新后各再读取一次。保留原始顺序并按发起者核验，网关不得代发。

连接与终态校验提交为 `830e28504444a081bc2b24e3e70d2558dd91df8b`。下方校准锁定该提交的树。每次请求须关联实际连接、连接内序号以及适用的 HTTP/2 流。用 CLI 会话的任务开始、最终回答、任务完成和逐响应计量核对模拟服务的终态。压缩后的上下文估算不能替代上游计量。只导出限定的合成协议字段、关联序号、数值和摘要，遇到未知字段停止导出。

在 [GitHub Actions](https://github.com/zuchengchen/sub2api/actions) 独立核对实际运行记录。仓库通用权限显示启用也可能存在 fork 暂停提示。推送成功、零运行、排队中、交叉编译成功都无法证明真实 Mac 已执行。没有成功运行和完整样本时暂停合入。

核实仓库、工作流文件、事件、分支、提交、运行 ID、尝试号、运行器系统与架构、所有步骤的完成状态以及产物 ID 和有效期。产物名为 `codex-macos-reference-<run>-<attempt>`，保留七天。独立校验下载归档摘要。只允许解出本次唯一的脱敏 `macos-reference.json`，再以同一成功尝试日志的 `Reference SHA-256` 校验 JSON。不要用文件自行计算的摘要充当预期值。禁止公开原始请求、令牌、日志、证书、私钥或原始 ClientHello。

## 在独立目录还原与校准

从产品工作树根目录执行。使用已验证的 Go 1.27.5、对应离线依赖、Python 3.10 以上版本和绝对路径。下列 `REVISION` 取自已核实的成功运行。没有真实运行时也可用连接与终态校验提交做本地校准，结果仅供诊断。若重试提交改变了录制源码或工作流，须复核并更新独立基准，不能直接放宽树校验。

`PACKAGE_REPORT` 是本次独立下载核验的 Mac 包清单 JSON。其 `verified_without_execution` 数组首项包含 `metadata`、`sha256` 和 `files`，分别为包内 codex-package.json 对象、压缩包 SHA-256 和相对文件名到 SHA-256 的完整映射。两个 Linux 目录分别取本次系统信任和自定义 CA 的官方直连结果，均应包含原始 WS 侧录、HTTP/2 收尾记录、各场景隔离目录下的 CLI 会话、模型目录、六个场景、完整网络跟踪和元数据。

```bash
set -euo pipefail
umask 077
export GOPROXY=off GOTOOLCHAIN=local GOTELEMETRY=off
tools=backend/tools/codexgolden/macos
PRIVATE_TMP=$(mktemp -d)
git fetch origin refs/heads/feature/codex-01800-macos-reference
git merge-base --is-ancestor "$REVISION" FETCH_HEAD
test "$(git rev-parse "$REVISION^{tree}")" = b6ab8edc9a063e60233e162eeb25d6bfbb2f0cd7
mkdir "$PRIVATE_TMP/direct"
git archive "$REVISION" backend/go.mod backend/go.sum backend/tools/codexgolden |
  tar -xf - -C "$PRIVATE_TMP/direct"
cp "$tools/compare.py" "$tools/test_compare.py" "$PRIVATE_TMP/direct/$tools/"
cd "$PRIVATE_TMP/direct"
bash "$tools/build.sh" "$PRIVATE_TMP/recorder"
python3 -I -B "$tools/test_compare.py" \
  --recorder "$PRIVATE_TMP/recorder" --packages "$PACKAGE_REPORT" \
  --reference "$LINUX_SYSTEM_REFERENCE" --mode system_roots_namespace
python3 -I -B "$tools/test_compare.py" \
  --recorder "$PRIVATE_TMP/recorder" --packages "$PACKAGE_REPORT" \
  --reference "$LINUX_CUSTOM_REFERENCE" --mode custom_ca_rustls_h2
```

产品树只提供离线校对代码。测试分支的 `capture.py`、`preflight.py`、Go 源码和构建脚本均取自上面核实的录制提交。不要在产品源码目录直接加载缺少对应文件的比较器，也不要混用测试分支自带的旧版比较器。

两轮校准均须真实执行全部用例。用同版直连数据校准版本漂移、错误身份、403、删帧、重复字段、截断、错序、日历与权限变化、伪 CI 身份、压缩帧长度和来源不符。校准过程的内存对象及单场景投影不能作为验收样本。

## 两种信任环境的跨平台比较

沿用上面的独立目录。将 `NOT_BEFORE_NS` 设为首次正式录制前记录的本次 UTC 纳秒时间，勿从产物倒推。Linux 录制时间为整秒，记录时间边界后应在下一完整秒或之后开始录制。核实 `RUN_ID` 为工作流运行 ID，`RUN_ATTEMPT` 为实际成功尝试号。比较器只接受未使用的输出路径。

```bash
python3 -I -B "$tools/compare.py" \
  --revision "$REVISION" --run "$RUN_ID" --attempt "$RUN_ATTEMPT" \
  --sha256 "$JSON_SHA256" --not-before-ns "$NOT_BEFORE_NS" \
  --macos "$MACOS_REFERENCE_JSON" \
  --linux-custom "$LINUX_CUSTOM_REFERENCE" \
  --linux-system "$LINUX_SYSTEM_REFERENCE" \
  --output "$PRIVATE_TMP/cross-platform.json"
```

核实退出码为零，报告属于本次运行，两种信任环境各有六个完整且一一匹配的场景。检查客户端和版本头、报头顺序、模型读取、HTTP 版本和 H2 参数、WS 握手及帧顺序、工具输入与返回、授权恢复、压缩、续接、终态和关闭。WS 401 成功升级后可能预热或直接进入首轮，两端必须匹配。其他 WS 场景仍须预热。授权令牌端点允许按实测省略版本和 UA，各字段出现时均须有一致证据。

仅允许独立冷启动模型请求的先后、UA 中的平台及架构、固定合成提示前 CLI 生成的日期及时区、连接绝对编号、按字段识别的时钟与动态标识、压缩帧字节长度等已限定变化。权限文本、工具内容和用户输入逐项核查。对辅助请求数量和顺序差异逐项复核。未知请求、缺失或矛盾证据均不能通过。

查看每个场景的 `physical_evidence`。系统信任下检查工具首轮和回传是否共用同一条 HTTP/1.1 连接，401 后应使用新连接。自定义 CA 下检查每个 HTTP/2 请求的帧顺序、窗口更新和关闭。核心流重置、截断或缺失均不能通过。辅助流重置和未确认关闭等逐项列入 `mandatory_review`，须结合原始方向、服务端交付记录与 CLI 终态人工复核。客户端发送的 END_STREAM 只能证明请求方向结束，不能推断客户端收到了响应最后一帧。HTTP/1.1 请求序号也不能单独证明收到响应 EOF。

报告始终保留 `transport_review_required`。核实每条连接的 TLS 与 ALPN 观察、差异字段及摘要，再结合官方源码、两条网关实际连接和 HTTP/2 帧证据记录影响。直连结果只证明本次比较范围。任何未解释差异都应暂停合入。
