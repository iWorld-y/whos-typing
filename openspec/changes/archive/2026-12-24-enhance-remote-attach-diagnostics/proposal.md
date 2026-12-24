# Proposal

## Why

已有 SSH 窗格自动接入失败时，CLI 无法区分目标窗格的新输出、人工输入与前台占用。构建刚结束时，短暂的收尾输出也可能让一次确认失效。

## What Changes

- 自动接入先等待目标窗格短暂静默，再发起一次接入。CLI 支持调整等待上限和关闭等待。
- 提供带会话 ID、原因码及下一步建议的诊断，支持 JSON 输出。
- 保留窗口确认与终端写入边界的复查，确认失效时保留人工输入。

## Capabilities

### Modified Capabilities

- `agent-terminal-control`：增加已有 SSH 窗格的 Bash 接入诊断和稳定等待。

## Impact

涉及 CLI、版本 2 的控制协议、窗口确认和每个窗格独立的终端状态。
