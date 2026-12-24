## ADDED Requirements

### Requirement: 自动接入等待目标窗格稳定

自动接入已有 SSH 窗格的 Bash SHALL 默认等待目标连续静默 500ms，默认总等待上限为 3s。CLI SHALL 支持以 `--wait-stable` 指定上限，`0` 或 `0s` 关闭等待。在等待期间的人工输入或可观测的前台变化 SHALL 结束请求。目标达到静默且仍符合接入条件时，系统 SHALL 仅发起一次接入。确认开始后，目标输入、输出或可观测的前台变化 SHALL 使本次确认失效。系统 SHALL 在写入前复查，保留人工输入。

#### Scenario: 另一窗格持续输出

- **WHEN** 执行接入的目标窗格停在远端 Bash 空提示符，同标签页另一窗格持续刷新
- **THEN** 另一窗格的输出不影响目标达到稳定并接入

#### Scenario: 目标输出后恢复静默

- **WHEN** 目标在总等待上限内结束输出，随后静默至少 500ms 且仍允许接入
- **THEN** 系统仅发起一次接入

#### Scenario: 等待耗尽

- **WHEN** 目标持续输出导致稳定等待超时
- **THEN** 系统返回 `terminal_output` 且不向目标发送接入命令

#### Scenario: 等待或确认期间出现人工输入

- **WHEN** 目标窗格收到人工输入
- **THEN** 接入请求失效，返回 `human_input` 并保留人工输入

### Requirement: 接入诊断可机器读取

CLI 接入 SHALL 支持 `--json`，成功和失败均输出有效 JSON，失败退出码保持非零。失败结果 SHALL 提供会话 ID、人可读说明、下一步建议，以及 `human_input`、`terminal_output`、`foreground_busy` 或 `unknown` 原因码。握手 SHALL 保持协议版本 2，通过 `attach_diagnostics` 能力位识别支持诊断和稳定等待的窗口。

#### Scenario: 目标前台被占用或状态变化

- **WHEN** 检测到目标前台进程组已变化，或者接管、排队命令或粘贴阻止接入
- **THEN** CLI 返回 `foreground_busy`、会话 ID 和可执行的建议，不发送接入命令

#### Scenario: 窗口未声明新能力

- **WHEN** 新 CLI 连接支持版本 2 但未声明接入诊断能力的窗口
- **THEN** CLI 保留原有接入路径或明确提示升级，无法归因的失败标为 `unknown`
