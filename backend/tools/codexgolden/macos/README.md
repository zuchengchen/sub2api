# Codex CLI 0.180.0 的 macOS 隔离预检

专用分支 `feature/codex-01800-macos-reference` 上的工作流当前只做隔离条件核查。公开仓库的标准 macOS 15 Intel 和 Apple Silicon 临时机分别按固定的官方提交、发行包和模型目录摘要校验下载，再编译独立录制器。工作流不执行 CLI，也不上传录制结果。旧版组合沙箱预检曾退出 71。

唯一的特权命令为 `/usr/bin/sudo -n -- /sbin/pfctl -s info`，用于读取现有包过滤器状态。仅打印架构、分类和未开始录制的标识。禁用、命令异常或状态不明确均停止，不启动过滤器、不装载规则、不更改系统信任或创建测试用户。即使状态为启用，也只说明可继续评估，不能凭此宣称隔离成立。

后续录制前应证明专用非管理用户、全部后代、原生工具沙箱及每场独立回环许可均符合要求。应覆盖其他端口、IPv6、非回环、UDP、DNS、代理代发和继承连接，独立核验拒绝和允许结果。必须确认运行器控制通道正常，并在清理后复查身份、进程、连接、规则和用户级信任。证据不足时保持停止。

## Linux 离线校准

`compare.py` 和比较测试基于 `czc-v2026.12.25.2`。从分支根目录执行。使用私有临时目录、已验摘要的发行包清单和同一轮两份独立直连样本。所有输入均为绝对路径。

```bash
set -euo pipefail
umask 077
M=backend/tools/codexgolden/macos
export CODEXGOLDEN_RECORDER="${PRIVATE_TMP:?}/recorder"
export CODEXGOLDEN_PACKAGES="${PACKAGE_REPORT:?}"
export CODEXGOLDEN_CUSTOM_REFERENCE="${LINUX_CUSTOM:?}"
export CODEXGOLDEN_SYSTEM_REFERENCE="${LINUX_SYSTEM:?}"
bash "$M/build.sh" "$CODEXGOLDEN_RECORDER"
python3 -IB -m unittest discover -s "$M" -p 'test_*.py'
```

发现模式对两个环境分别运行校准，并保留独立的头字段、连接、终态和隔离预检测试。原单一环境参数入口仍可用。校准结果不计入 12 项真实 Mac、12 项 Linux 直连及 48 项网关对照。缺失样本、截断、错序、核心流重置或终态不符均不能通过正式验收。
