## ADDED Requirements

### Requirement: 受管及独立 SSH 执行前校验主机

受管 SSH 的同步和异步命令及独立 SSH 执行 MUST 支持通过期望主机名或 IP 在远端执行上下文中核验目标。

#### Scenario: 匹配后执行

- **WHEN** 目标的实时主机名或接口 IP 匹配
- **THEN** 允许执行，受管会话同时刷新核验身份

#### Scenario: 观测缺失或不符

- **WHEN** 实时身份无法确认或不匹配
- **THEN** 拒绝业务命令，受管会话不创建运行记录，独立执行返回非零，SSH 主机密钥验证与禁止直连回退仍然生效

#### Scenario: 查询传输状态

- **WHEN** 使用独立 `ssh status`
- **THEN** 仅报告复用传输状态
