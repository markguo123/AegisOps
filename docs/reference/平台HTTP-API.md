# V4 平台 HTTP API

基线为 main@45248fb。本页列出主要业务入口，完整路由与请求校验见[服务端注册](../../internal/server/server.go)。运维探针使用 GET /healthz、GET /readyz，版本查询使用 GET /version。

| 任务 | 方法与路径 | 行为 |
|---|---|---|
| 登录与退出 | POST /api/v1/auth/login、POST /api/v1/auth/logout | 建立或退出平台登录会话 |
| 查询当前身份与范围 | GET /api/v1/auth/me、GET /api/v1/auth/access、GET /api/v1/auth/scope | 查询当前用户、访问能力与范围 |
| 发起巡检 | POST /api/v1/scans | 建立按授权范围执行的巡检任务 |
| 查询与取消巡检 | GET /api/v1/scans/{id}、POST /api/v1/scans/{id}/cancel | 查询任务状态或请求取消 |
| 管理集群 | GET /api/v1/clusters、POST /api/v1/clusters、PATCH /api/v1/clusters/{id} | 列表、登记与更新 |
| 发现公开申请目标 | GET /api/v1/access-catalog | 登录即可；q 按公开名称或环境做字面包含搜索，offset 默认 0，limit 默认 20、最大 100；data 为条目数组 |
| 管理申请目录 | GET /api/v1/clusters/{id}/access-catalog、PUT /api/v1/clusters/{id}/access-catalog | 仅平台管理员；读取和按版本修改配置，不连接 Kubernetes |
| 检查现有集群 | POST /api/v1/clusters/{id}/check | 执行连通性检查 |
| 用户与授权 | /api/v1/users、/api/v1/roles、/api/v1/grants | 用户、角色及资源授权管理 |
| 平台设置 | GET /api/v1/settings/{group}、PATCH /api/v1/settings/{group} | 读取及更新配置组 |
| 审计 | GET /api/v1/audit/events、GET /api/v1/audit/events/{id} | 分页筛选事件与查看详情 |
| Chat | /api/v1/sessions | 会话、时间线、SSE、问答、审批、停止与分支 |

平台授权和目标集群 RBAC 见[安全架构](../architecture/安全架构.md)。Chat 路由和展示事件见 [Chat 会话 API 与事件](Chat会话API与事件.md)。报告、记忆与审批的设计入口见[文档首页](../README.md)。

V4.1 目录 PUT 字段为 expectedVersion（必填整数，首次为 0）、enabled、name、environment、purpose、instructions。拒绝额外字段及非法控制字符；目的和说明允许换行、制表。名称与环境各最多 100 字，目的 1000 字，说明 2000 字；启用时名称不能为空。成功返回新 version 和随机 entryId，版本竞争返回 409。GET 未配置的现有集群返回 enabled=false、version=0；升级后均不自动公开。配置和审计同事务提交。

公开条目仅返回 entryId、name、environment、purpose、instructions、version，不返回 clusterId、连接信息或 Namespace。目录不授予访问权限。读写沿用登录和浏览器防伪校验；写入再次核验管理员账号状态。目录配置界面见集群详情，本人入口为 `/app/permissions`，处理入口为 `/app/access-requests`。

## V4.1 自助申请

以下均以 `/api/v1` 为前缀，需登录；浏览器写入沿用 Cookie 与 CSRF 校验。详情逐对象核验归属或当前处理资格。

| 方法与路径 | 请求与响应 |
|---|---|
| GET /me/capabilities | requestsEnabled、canApply、canConfigureCatalog、默认/最长申请天数和能力选项；不枚举资产 |
| GET /me/access | 本人当前可读集群的 ID、名称、来源规则及 Namespace 能力期限；不连接集群，无授权返回空数组 |
| POST /access-requests | 必须带 Idempotency-Key（8–128 字节）；同键同内容返回原申请，同键异文 409；返回 200 与申请对象 |
| GET /me/access-requests | offset 默认 0，limit 默认 20、最大 100；仅本人申请 |
| GET /me/access-requests/{id} | 本人详情和公开时间线；跨用户和不存在均为 404 |
| POST /me/access-requests/{id}/actions | action 为 supplement/confirm/withdraw，expectedVersion 必填；仅 supplement 携带完整 input |
| GET /access-requests | 按当前资格过滤的未结队列；同样使用 offset/limit，无资格返回空数组 |
| GET /access-requests?view=all | 管理端「全部申请」历史：q 模糊匹配用户名、显示名、集群与申请数据（含 Namespace），status 与 from/to（RFC3339）筛选，按申请时间倒序，offset/limit 分页；结果仍受当前处理资格约束 |
| GET /access-requests/{id} | 当前处理资格检查后的独立管理视图，含内部绑定、全期覆盖/缺口预览、委派期限上限、能否长期批准、申请人快照与当前账号回填、本单授权状态 |
| POST /access-requests/{id}/decisions | 必须带 Idempotency-Key；action 为 resolve/request_info/approve/reject，expectedVersion 与公开 note 必填；批准可用 longTerm 代替 durationDays |
| GET /me/access-notifications | 本人最近 50 条决定通知，可凭 requestId 恢复详情；不包含内部映射 |

提交 input：entryId/catalogVersion（目录选择时必须匹配启用条目的当前版本），或 clusterName；namespace 为具体名称或待定位时留空；application、environment、team 为业务定位信息；capabilities 为 diagnose/operate/exec 的非空无重复集合；longTerm=true 表示长期使用且 durationDays 必须为 0，否则 durationDays 为 1–30；reason 非空、最多 2000 字。禁止 applicantId、clusterId、角色和任意 actions 等额外字段。首次建议 7 天。诊断映射 read/logs，运维映射 read/operate，容器诊断映射 read/operate/exec。

每人每分钟最多新建 5 单、同时最多 20 单未结；限额判断不按目标存在性分支。同一键的重复受理不重复计数。纯手填名称不查集群注册表，统一进入 pending_location；目录目标明确且含 Namespace 时进入 pending_review。响应公开输入、动作、状态、version、时间与时间线；确认前不含内部 clusterId。提交与每次决定写入操作当时的身份快照（用户名、显示名、来源、内部 ID）；旧记录缺少快照时管理端回填当前账号信息并标记。批准后的 approval 才包含实际获授的集群 ID、Namespace、动作、截止时间或长期标记。管理端详情另有 grantState（active/partial/inactive/unverifiable/none），与审批结果分开展示。

resolve 仅平台管理员可用，携带 clusterId、publicName、namespace，将目标交本人按新版本确认；不会直接批准。approve 携带 capabilities 和 durationDays，仅允许原动作的子集及更短期限，并受当前委派上限约束；长期申请可由平台管理员以 longTerm=true 批准为长期（不设到期时间），也可改为限时；限时申请只能维持或缩短期限，委派处理人不能签发长期授权。request_info/reject 只需公开说明，不能夹带目标或授权字段。批准时计算全期缺口，不修改旧 Grant，原依据和新依据逐动作关联。竞争返回 409，越界对象 404，操作无资格 403，参数错误 400；决定拒绝用业务状态 rejected 表示。

`platform.self_service_enabled=false` 是静态暂停开关：新写入返回中性 403，历史、通知及有效授权保留。新表由 schema V26–V28 迁移，SQLite/MySQL 共用。操作说明见[申请权限与处理申请](../guides/申请权限与处理申请.md)。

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
