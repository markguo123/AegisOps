# V4 平台 HTTP API

基线为 main@45248fb。本页列出主要业务入口，完整路由与请求校验见[服务端注册](../../internal/server/server.go)。运维探针使用 GET /healthz、GET /readyz，版本查询使用 GET /version。

| 任务 | 方法与路径 | 行为 |
|---|---|---|
| 登录与退出 | POST /api/v1/auth/login、POST /api/v1/auth/logout | 建立或退出平台登录会话 |
| 查询当前身份与范围 | GET /api/v1/auth/me、GET /api/v1/auth/access、GET /api/v1/auth/scope | 查询当前用户、访问能力与范围 |
| 发起巡检 | POST /api/v1/scans | 建立按授权范围执行的巡检任务 |
| 查询与取消巡检 | GET /api/v1/scans/{id}、POST /api/v1/scans/{id}/cancel | 查询任务状态或请求取消 |
| 管理集群 | GET /api/v1/clusters、POST /api/v1/clusters、PATCH /api/v1/clusters/{id} | 列表、登记与更新 |
| 检查现有集群 | POST /api/v1/clusters/{id}/check | 执行连通性检查 |
| 用户与授权 | /api/v1/users、/api/v1/roles、/api/v1/grants | 用户、角色及资源授权管理 |
| 平台设置 | GET /api/v1/settings/{group}、PATCH /api/v1/settings/{group} | 读取及更新配置组 |
| 审计 | GET /api/v1/audit/events、GET /api/v1/audit/events/{id} | 分页筛选事件与查看详情 |
| Chat | /api/v1/sessions | 会话、时间线、SSE、问答、审批、停止与分支 |

平台授权和目标集群 RBAC 见[安全架构](../architecture/安全架构.md)。Chat 路由和展示事件见 [Chat 会话 API 与事件](Chat会话API与事件.md)。报告、记忆与审批的设计入口见[文档首页](../README.md)。

## 创建巡检的请求字段

| JSON 字段 | 用途 |
|---|---|
| clusterId | 选择目标集群 |
| scope | 选择本次巡检范围类型 |
| namespace | 提供命名空间目标 |
| pod | 提供 Pod 目标 |
| preset | 选择巡检档位 |
| format | 报告产物格式，支持 json、markdown；空值使用 json |

入口根据 scope 与用户权限解析实际目标，并在创建任务前拒绝无权或无效的范围。字段由 [scanRequest 与范围检查](../../internal/server/scans.go)定义。

## 响应格式与错误处理

| 场景 | 字段 |
|---|---|
| 平台 JSON 成功响应 | request_id、timestamp、data，带分页时另有 pagination |
| 平台 JSON 失败响应 | request_id、timestamp、error.code、error.message |
| 页码分页 | page、page_size、total、total_pages；列表项位于 data.items |
| 会话 API JSON 错误 | error 字符串 |
| Chat SSE | 以连接控制帧与事件契约传递运行状态 |

平台响应结构见[响应实现](../../internal/server/response.go)。不同端点可能使用游标、文件下载或流式传输，客户端应按端点区分响应。完整注册入口见 [V4 HTTP 路由清单](HTTP路由清单.md)。
## 示例与常见错误

创建命名空间巡检时使用已登记且有权限的 clusterId。

~~~json
{"clusterId":"cluster-example","scope":"namespace","namespace":"example","preset":"standard","format":"json"}
~~~

创建成功返回 HTTP 202，data 中为任务记录。用 GET /api/v1/scans/{id} 跟踪任务状态。请求字段错误返回 400，未验证身份返回 401，目标范围越权返回 403，已有任务运行导致的冲突返回 409。查询不可见或不存在的任务按接口返回 404。定义见[巡检处理器](../../internal/server/scans.go)。

平台常规页码查询使用 page 与 page_size，错误响应以 error.code 和 error.message 为准。审计检索使用 cursor 和 limit，可同时按 clusterId 或 eventType 等条件筛选。审计时间、分页和游标不合法时返回 400。定义见[审计处理器](../../internal/server/audit.go)。
