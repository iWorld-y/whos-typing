## ADDED Requirements

### Requirement: 命令受理与等待
窗口 SHALL 在版本 2 的 hello 中声明 command_tracking 能力，按原有会话准入规则受理命令并分配稳定 command_id，允许异步提交和按 ID 只读查询、重新等待。系统 SHALL 保持旧同步调用的输出与退出码。

#### Scenario: 异步提交
- **WHEN** CLI 使用 --async 提交到唯一或指定的就绪会话
- **THEN** 受理后立即返回 command_id 和实际 session_id，拒绝时不返回成功凭据

#### Scenario: 等待超时后继续追踪
- **WHEN** 已受理命令首次同步等待或后续 command wait 超时
- **THEN** 返回同一 ID 并标明 wait_timeout，后续 status 和 wait 不重放命令，只提供状态、耗时、退出码及必要提示，不返回命令输出

#### Scenario: 旧窗口
- **WHEN** 窗口未声明追踪能力
- **THEN** 同步执行仍使用原协议，异步和按 ID 操作提示升级且不提交命令

### Requirement: 依据完成证据保留命令状态
系统 SHALL 在窗口进程内跨会话保留 running 命令及最近 256 条终态记录。系统 SHALL 区分 completed、interrupted、unknown，不从会话恢复就绪推断成功。

#### Scenario: 可靠完成
- **WHEN** 受管 SSH 收到匹配的 DONE，或本地及传统 Bash 在有效绑定中收到开始和结束标记
- **THEN** 即使初次等待已超时，也保留 completed、原退出码和固定耗时

#### Scenario: 确认取消
- **WHEN** 排队命令在确认未发送时被取消
- **THEN** 标记 interrupted，不编造退出码

#### Scenario: 完成证据丢失
- **WHEN** 通道断线、Bash 退出、检测到钩子失效、人工恢复放弃等待或会话关闭，且已发送的命令没有完成通知
- **THEN** 标记 unknown，不重放，关闭后查询仍返回所属会话和关闭说明

#### Scenario: 记录失效
- **WHEN** 查询不存在、已淘汰或重启前的 ID
- **THEN** 明确报告命令 ID 不存在或已失效
