## Why

Issue #11。多个 SSH 窗格可能连接同一台或不同主机，且标题可编辑。调用方需要通过会话 ID 定位窗格，并在执行前确认目标主机。

## What Changes

- 为会话列表、当前会话及状态提供结构化远端身份和来源。
- 为同步、异步和独立 SSH 执行提供可选的 `--expect-host`。
- 断线、钩子失效或重新接入时丢弃旧身份。
- 在控制协议版本 2 中独立声明身份校验能力。

## Capabilities

### New Capabilities

### Modified Capabilities

- `session-routing`：按会话 ID 返回远端身份快照。
- `agent-terminal-control`：接入 Bash 的实时核验与旧窗口拒绝。
- `managed-ssh-session`：受管 Bash 核验与独立 SSH 执行校验。

## Impact

涉及 CLI、控制协议、远端 Bash、受管 SSH 组件、独立 SSH 及其验收脚本。
