# 官方 Codex 0.177.3 跨平台直连对照

本目录只在合成回环测试环境使用。它检查官方客户端之间的兼容性。Linux 网关两种入口、Rust 请求证据、故障注入、性能和生产观察分别验收。

## 测试分支与产物

专用测试分支 `feature/codex-01773-macos-reference` 以 `47df5bcb86691022a143cdfffa45ecbec289ac59` 为基线。以下六个文件是相对基线的完整差异。其中 `fakeupstream.go` 还检查 HTTP/1.1 的最后一个空分块是否完整写出，避免把截断的 SSE 计为成功。其余录制器源码、`backend/go.mod` 和 `backend/go.sum` 保持基线版本。

- `.github/workflows/codex-macos-01773.yml`
- `backend/tools/codexgolden/fakeupstream.go`
- `backend/tools/codexgolden/mac_record_test.go`
- `backend/tools/codexgolden/macos/build.sh`
- `backend/tools/codexgolden/macos/capture.py`
- `backend/tools/codexgolden/macos/preflight.py`

工作流只接收指定仓库及分支的 push，要求 GitHub 托管的 macos-15 非 root 运行器，仓库令牌只读，checkout 不持久化令牌。下载阶段以官方 rust-v0.177.3 的 tag 对象、提交、发行包摘要、包内完整常规文件清单及 models.json 摘要校核来源，按实际运行架构选包。录制器显式选择公共模拟服务和合法性检查，单独编译，不加载网关。macOS 上没有 strace 验收。

录制阶段使用隔离 HOME 和合成授权。官方 CLI 进程受到 sandbox-exec 约束，IP 出站只允许当次临时模拟服务和本地拒绝代理的回环端口。启动前检查允许端口、拒绝端口和工具嵌套沙箱。自定义 CA 模式只把证书交给测试 CLI，系统信任模式只在临时运行器的用户域加入临时钥匙串和短期 CA。核对显式链、添加前的拒绝、添加后的通过以及清理后的拒绝，恢复临时运行器的用户钥匙串搜索列表。任何一步失败即停止，不提权、不改系统钥匙串、不切换信任方式，不改生产主机。

每种信任环境各跑六个场景。只有两组都完成，包括对应 Go 测试的完整退出记录，才生成单份 `macos-reference.json`。文件包含来源和版本、选用架构和系统、时间与任务身份、包内各文件摘要、两份测试回执及按请求的脱敏结构。不会上传原始请求、授权、响应内容、私钥、CA、环境文件、日志或者原始 ClientHello。CI 产物名为 `codex-macos-reference-<run>-<attempt>`，保留七天。原始样本随运行器销毁。

从 GitHub 成功运行记录独立核对仓库、分支、提交、任务 ID、尝试号、系统与架构、产物 ID 和归档摘要。解包后以任务日志中的 `Reference SHA-256` 核对 JSON 文件。归档与 JSON 是两个不同的摘要。无运行记录、运行失败、证据过期、权限不符或任一条件缺失均不能通过。

## 本地离线校准

在独立目录还原推送给 GitHub 的录制器，并仅复制离线校对代码。录制器与网关源码分别固定，防止候选实现影响官方参考。使用固定 Go 1.27.5、已经准备好的依赖和 Python 3。指定私有临时目录，路径使用绝对路径。以下 `CALIBRATION` 是包括 `ws_initial.jsonl` 及 `raw/ws_initial-ws-connections.json` 的本次 Linux 系统根合成样本目录，`PACKAGE_REPORT` 是本次独立核验的两个 macOS 包清单。

```bash
set -euo pipefail
umask 077
export GOPROXY=off GOTOOLCHAIN=local GOTELEMETRY=off
tools=backend/tools/codexgolden/macos
REVISION=30f2097355f20ada4839e29d3227684a14132a61
git fetch origin refs/heads/feature/codex-01773-macos-reference
test "$(git rev-parse FETCH_HEAD)" = "$REVISION"
mkdir "$PRIVATE_TMP/direct"
git archive "$REVISION" backend/go.mod backend/go.sum backend/tools/codexgolden |
  tar -xf - -C "$PRIVATE_TMP/direct"
cp "$tools/compare.py" "$tools/test_compare.py" "$PRIVATE_TMP/direct/$tools/"
cd "$PRIVATE_TMP/direct"
bash "$tools/build.sh" "$PRIVATE_TMP/recorder"
python3 -I -B "$tools/test_compare.py" \
  --recorder "$PRIVATE_TMP/recorder" \
  --reference "$CALIBRATION" \
  --packages "$PACKAGE_REPORT"
```

用自定义 CA 的独立样本作为 CALIBRATION 并加上参数 `--mode custom_ca_rustls_h2` 再校准一次。校准按真实合成样本建立正例，并在私有副本上注入 403、删帧、版本漂移、重复字段、侧录截断和异常终态。另检验多行、转义键、续行、重复测试结果、伪运行身份、日历与权限变化、模型读取顺序和压缩体长度。测试中构造的内存对象和单场景投影均无验收效力。

## 两种信任环境的跨平台比较

从首次正式录制之前的本次任务 UTC 时间记录取得 `NOT_BEFORE_NS`。分别完成同版 Linux 直连与完整网关测试，保存两份独立的 Linux 官方直连参考目录。检查 linux/amd64、官方二进制、源码、模型、六场景、CLI 版本、原始 WS 侧录摘要、网络跟踪和完整响应证据。保留原始证据以供本地复核。

```bash
python3 -I -B "$tools/compare.py" \
  --revision "$REVISION" --run "$RUN_ID" --attempt "$RUN_ATTEMPT" \
  --sha256 "$JSON_SHA256" --not-before-ns "$NOT_BEFORE_NS" \
  --macos "$MACOS_REFERENCE_JSON" \
  --linux-custom "$LINUX_CUSTOM_REFERENCE" \
  --linux-system "$LINUX_SYSTEM_REFERENCE" \
  --output "$PRIVATE_TMP/cross-platform.json"
```

比较器按信任模式和场景一一对应。它要求模型读取次数、请求方法和目标、客户端和协议版本、报头顺序及归一化后的值、连接复用和请求索引、HTTP 版本及 H2 参数、WS 握手和帧顺序、输入和工具回传、续接、压缩、授权恢复及响应事件和终态相同。WS 401 可观察到成功升级后先预热或直接首轮两种路径，两侧必须匹配。其余 WS 场景均要求预热。

已限定的变量包括独立冷启动模型请求的到达先后、真实 UA 中的平台及架构、固定合成提示之前由 CLI 生成的环境日期及时区、连接绝对编号、已有规范化器按具体字段识别的时钟与动态标识、压缩帧字节长度。权限文本、工具内容和普通输入保持逐项校核。任何无法解释的协议差异均会停止比较。只有全部 12 对通过才以独占创建写入结果。

TLS 参数按实际连接另列差异字段与双方摘要，差异需要结合官方源码、真实平台、协商记录以及 Linux 候选证据逐项复核。结果中的 `transport_review_required` 始终为真。该结果只说明两组官方客户端的业务协议对照，不能代替 TLS 复核、Linux 候选验收或发布审批。

比较器逐行检查原始 JSONL 的行尾、序号和请求类型。报告里的 `record_order` 包含驱动程序的辅助请求。两侧非核心请求数量或顺序有差异时，必须核查原因。未知请求、丢帧、重复行、调换顺序和文件截断均阻止通过。
