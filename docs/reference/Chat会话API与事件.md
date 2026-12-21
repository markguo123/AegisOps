# Chat 会话 API 与事件

适用 V4 main@45248fb。展示协议为 v2，会话 HTTP 路由前缀为 /api/v1/sessions。

| 会话路由后缀 | 方法 | 用途 |
|---|---|---|
| /{id}/timeline | GET | 读取时间线 |
| /{id}/stream | GET | 订阅 SSE |
| /{id}/send-message | POST | 提交用户消息 |
| /{id}/question | GET / POST | 查询或答复提问 |
| /{id}/approve | POST | 提交审批决定 |
| /{id}/cancel | POST | 请求停止 |
| /{id}/branch | GET / POST | 查询分支来源或创建分支 |
| /{id}/environment-summary | POST | 校验本人通用会话及目标集群范围，对手写摘要脱敏 |

SSE 可通过查询参数 after 或请求头 Last-Event-ID 指定游标，同时提供时两者需一致。业务事件和传输控制帧分别处理。

| 类别 | 类型 |
|---|---|
| 本轮运行 | turn.status |
| 正文 | message.started、message.delta、message.completed、message.failed |
| 工具与交互 | tool.updated、interaction.updated |
| 提示、用量与计划 | notice.created、usage.updated、plan.updated |
| 连接控制 | stream.snapshot、stream.reset_required、stream.fatal |

连接控制帧不占用持久业务序号。运行状态包括 pending、running、waiting、done、failed、canceled。waiting 细分提问、审批或 Secret 同意。正文及交互事件写入前执行脱敏。字段、枚举和路由以[协议类型](../../internal/sse/contract.go)及[路由实现](../../internal/sessionapi/server.go)为准。

## 字段与合并规则

| 结构 | 字段 | 客户端处理 |
|---|---|---|
| 事件信封 | protocol_version、session_id、turn_id、seq、event_type、timestamp、data | 按会话及事件类型归并，业务事件用 seq 推进游标 |
| 快照 | protocol_version、session_id、cursor、turns、items、replay_floor、questions | 建立时间线基线；游标低于 replay_floor 时重取快照 |
| turn.status | turn_id、status、wait_reason、activity、usage、context_budget、final_message_id、revision | 以服务端状态更新运行与等待视图；终态可标识最终消息 |
| message.delta | message_id、part_id、revision、index、delta | 按消息与片段归属处理增量 |
| message.completed | message | 用完整消息替换暂存正文 |
| plan.updated | plan | 按版本更新完整任务清单 |

## 跨环境需求摘要

`POST /api/v1/sessions/{id}/environment-summary` 接收 `clusterId`、单行 `summary` 和可选的 `confirm`。来源必须是本人通用会话。预览与确认分别校验目标访问权限，响应 `data.summary` 仅用于填写新草稿。审计记录模式和结果，响应禁止缓存。

## 会话操作请求字段

| 操作 | JSON 字段 |
|---|---|
| 创建会话 | clusterId、id、name |
| 重命名会话 | name |
| 置顶会话 | pinned |
| 提交消息 | query、modelId、skills |
| 提交审批 | approvalId、interactionId、choice、expectedRevision |
| 创建分支 | turnId |

这些字段来自 [Session API 请求处理](../../internal/sessionapi/server.go)及[分支处理](../../internal/sessionapi/branch.go)。完整注册路径见 [V4 HTTP 路由清单](HTTP路由清单.md)。
