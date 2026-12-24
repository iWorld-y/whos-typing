## Why

CLI 等待超时后，会话稍后恢复就绪也无法说明原命令的退出码。重复执行可能造成重复写入。需要让调用方用同一个标识确认结果。

## What Changes

- 支持异步受理，支持同步超时后按命令 ID 查询和重新等待。
- 复用受管 SSH 完成通知和传统 Shell 标记，分开报告等待超时、命令状态和退出码。
- 窗口进程内跨会话保留运行中命令和最近 256 条终态记录，不保存命令输出，不跨重启持久化。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `agent-terminal-control` 增加命令受理、只读追踪和结果保留规则。

## Impact

涉及 CLI、本地协议、受管 SSH、本地 Shell 和传统 Bash 接入的命令处理及验收。不改变接入确认、主机身份识别或远端组件协议。
