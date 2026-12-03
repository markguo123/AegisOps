# AegisOps 产品 API 文档

本文面向前端、集成方、测试和服务端开发，定义 AegisOps 的认证、集群、授权、巡检、报告、Agent 会话、审批、模型、MCP、Skill、记忆和审计接口。当前 HTTP 契约按服务端路由与请求 DTO 编写。V5 任务和服务拆分接口采用独立目标契约，入口见第 19 节。

## 1. 基础约定

业务 API 根路径为 /api/v1，生产使用同源 HTTPS。除健康、版本和独立 MCP 路径外，业务章节中的简写路径均相对 /api/v1。请求默认 Content-Type: application/json，时间为 RFC 3339，ID 为不透明字符串。现有 DTO 同时存在 camelCase 和 snake_case，调用方按字段表传递。模型、用户和集群标识均使用服务端返回值。

### 1.1 认证方式

产品浏览器入口通过 BrowserGateway 建立 Cookie 会话。登录成功设置 HttpOnly 会话 Cookie 与可读取的 CSRF Cookie，响应为 expiresAt/user。HTTPS Cookie 名为 __Host-aegisops_session 和 __Host-aegisops_csrf。显式本地体验配置使用 aegisops_dev_session 和 aegisops_dev_csrf。Cookie 使用 Path=/、SameSite=Lax，安全入口设置 Secure。

浏览器修改请求发送同源 Origin 和 X-CSRF-Token，后者取当前 CSRF Cookie。登录要求正确 Origin，后续修改同时要求会话与 CSRF。Cookie 随请求携带，浏览器入口以 Cookie 确定用户。

底层平台 handler 支持 Authorization: Bearer 登录 Token，底层 login 的 data 含 token/expiresAt/user。浏览器网关将 Cookie 身份转换为内部 Bearer 调用，并隐藏登录 Token。已装配 BrowserGateway 时，users/*/tokens 返回 501 FEATURE_NOT_ENABLED。机器凭据管理端点的可用性取决于入口装配。

### 1.2 响应格式

平台 JSON 成功响应使用如下结构，data 和 pagination 按端点返回。

```json
{
  "request_id": "request-id",
  "timestamp": "2026-12-03T08:00:00Z",
  "data": {},
  "pagination": {"page": 1, "page_size": 20, "total": 1, "total_pages": 1}
}
```

平台错误响应包含 error.code 和 error.message。会话模块直接返回 JSON 对象或数组，常规错误为 {"error":"说明"}，协议升级错误另带 code/protocol_version/upgrade。SSE 返回 text/event-stream，下载返回附件，OIDC 使用重定向。客户端按端点格式处理。

```json
{
  "request_id": "request-id",
  "timestamp": "2026-12-03T08:00:00Z",
  "error": {"code": "invalid_argument", "message": "参数无效"}
}
```

X-Request-ID 关联日志与审计。平台分页 page 默认 1，page_size 默认 20、上限 100，兼容 pageSize。审计、记忆和 SSE 使用各自游标。

### 1.3 权限与错误

入口权限控制产品能力，对象权限控制当前会话、报告和目标的可见范围。资源操作还校验平台目标授权、审批绑定和 Kubernetes RBAC。拥有管理入口权限后，具体动作继续执行对象校验。账号停用、授权撤销和凭据版本变化在运行期重新复核。

| HTTP | 平台常见 code | 含义 |
|---|---|---|
| 400 | invalid_argument | 参数、上传格式或查询条件无效 |
| 401 | unauthorized | 未登录、凭据无效或认证失败 |
| 403 | forbidden | 当前动作越权、Origin/CSRF 校验失败或路径未登记 |
| 404 | not_found | 对象不存在或当前用户不可见 |
| 409 | conflict、CONFLICT | 当前状态、版本、目标身份或幂等键冲突 |
| 410 | gone | 报告正文已失效 |
| 413 | payload_too_large | 当前端点载荷超限 |
| 415 | unsupported_media_type | 报告缺少结构化形态 |
| 426 | UPGRADE_REQUIRED | 会话流要求协议 v2 |
| 429 | RATE_LIMITED 或端点错误码 | 登录或检测并发限制 |
| 500 | internal_error | 服务内部失败 |
| 501 | internal_error、FEATURE_NOT_ENABLED | 服务能力未装配或入口禁用 |
| 502 | internal_error | 模型上游不可达或返回不合规 |
| 503 | service_unavailable 或会话错误体 | 依赖、持久化或审计不可用 |

未知平台 API 在权限策略层默认返回 403，已进入 handler 的未知资源按各端点映射。状态码与 message 同时保留，调用方使用 request_id 定位具体请求。

### 1.4 重试与保密

当前 send-message 的 Idempotency-Key 缓存位于进程内，保留 24 小时。创建分支使用稳定身份。普通审批通过待确认状态、approvalId 和 revision 防重放。其余写接口仅按本节及各端点明确描述的语义重试，目标资源变更结果未知时读取状态核对。

密码、Cookie、Token、kubeconfig、模型 API Key 与 MCP headers 仅在受保护请求或专门的一次性交付响应中传递。读取配置使用 hasValue/hasKey 等安全状态。Secret 明文通道见第 10 节。

## 2. 完整路由目录

表中路径为完整 HTTP 路径。方法与路径逐项对应当前代码注册。BrowserGateway 的额外端点见第 4 节。参数化 action 的合法值在对应业务章节约束。

| 方法 | 路径 | 入口要求 | Handler |
|---|---|---|---|
| GET | `/healthz` | 公开 | `handleHealthz` |
| GET | `/readyz` | 公开 | `handleReadyz` |
| GET | `/version` | 公开 | `handleVersion` |
| POST | `/api/v1/auth/login` | 公开 | `handleLogin` |
| POST | `/api/v1/auth/logout` | 登录与对象范围 | `handleLogout` |
| GET | `/api/v1/auth/me` | 登录与对象范围 | `handleMe` |
| GET | `/api/v1/auth/access` | 登录与对象范围 | `handleAccess` |
| GET | `/api/v1/auth/scope` | 登录与对象范围 | `handleMyScope` |
| POST | `/api/v1/auth/password` | 登录与对象范围 | `handleChangePassword` |
| POST | `/api/v1/scans` | `scan.execute` | `handleCreateScan` |
| GET | `/api/v1/scans/{id}` | 登录与对象范围 | `handleGetScan` |
| POST | `/api/v1/scans/{id}/cancel` | 登录与对象范围 | `handleCancelScan` |
| POST | `/api/v1/clusters` | `cluster.manage` | `handleCreateCluster` |
| POST | `/api/v1/clusters/test` | `cluster.manage` | `handleTestCluster` |
| POST | `/api/v1/clusters/contexts` | `cluster.manage` | `handleClusterContexts` |
| GET | `/api/v1/clusters/workspace` | 登录与对象范围 | `handleClusterWorkspace` |
| PATCH | `/api/v1/clusters/{id}` | `cluster.manage` | `handleUpdateCluster` |
| POST | `/api/v1/clusters/{id}/check` | `cluster.manage` | `handleCheckCluster` |
| GET | `/api/v1/clusters` | `cluster.read` | `handleListClusters` |
| GET | `/api/v1/clusters/current` | `cluster.read` | `handleCurrentCluster` |
| GET | `/api/v1/clusters/{id}` | `cluster.read` | `handleGetCluster` |
| DELETE | `/api/v1/clusters/{id}` | `cluster.manage` | `handleDeleteCluster` |
| GET | `/api/v1/settings/{group}` | `settings.read` | `handleGetSettings` |
| PATCH | `/api/v1/settings/{group}` | `settings.write` | `handlePatchSettings` |
| POST | `/api/v1/settings/model/{action}` | `settings.write` | `handleModelCheck` |
| POST | `/api/v1/settings/mcp/check` | `*` | `handleMCPCheck` |
| GET | `/api/v1/settings/mcp/servers` | `*` | `handleListMCPServers` |
| PATCH | `/api/v1/settings/mcp/servers` | `*` | `handleUpdateMCPServer` |
| GET | `/api/v1/settings/model/profiles` | `settings.read` | `handleModelProfiles` |
| POST | `/api/v1/settings/model/profiles` | `settings.write` | `handleModelProfiles` |
| PATCH | `/api/v1/settings/model/profiles/{id}` | `settings.write` | `handleModelProfiles` |
| DELETE | `/api/v1/settings/model/profiles/{id}` | `settings.write` | `handleModelProfiles` |
| GET | `/api/v1/users` | `user.manage` | `handleListUsers` |
| POST | `/api/v1/users` | `user.manage` | `handleCreateUser` |
| PATCH | `/api/v1/users/{id}` | `user.manage` | `handleUpdateUser` |
| DELETE | `/api/v1/users/{id}` | `user.manage` | `handleDeleteUser` |
| GET | `/api/v1/roles` | `user.manage` | `handleListRoles` |
| GET | `/api/v1/grants` | `user.manage` | `handleListGrants` |
| GET | `/api/v1/grants/{id}` | `user.manage` | `handleGetGrant` |
| POST | `/api/v1/grants` | `user.manage` | `handleCreateGrant` |
| PATCH | `/api/v1/grants/{id}` | `user.manage` | `handleUpdateGrant` |
| DELETE | `/api/v1/grants/{id}` | `user.manage` | `handleDeleteGrant` |
| GET | `/api/v1/users/{userID}/tokens` | `user.manage` | `handleListTokens` |
| POST | `/api/v1/users/{userID}/tokens` | `user.manage` | `handleCreateToken` |
| PATCH | `/api/v1/users/{userID}/tokens/{id}` | `user.manage` | `handlePatchToken` |
| DELETE | `/api/v1/users/{userID}/tokens/{id}` | `user.manage` | `handleDeleteToken` |
| GET | `/api/v1/skills` | `skill.read` | `handleListSkills` |
| GET | `/api/v1/skills/{name}` | `skill.read` | `handleGetSkill` |
| POST | `/api/v1/skills/import` | `skill.manage` | `handleImportSkills` |
| POST | `/api/v1/skills/import-procedural` | `skill.manage` | `handleImportProceduralDocs` |
| POST | `/api/v1/skills/import-zip` | `skill.manage` | `handleImportProceduralZip` |
| PATCH | `/api/v1/skills/{name}/enabled` | `skill.manage` | `handlePatchSkillEnabled` |
| GET | `/api/v1/audit/events` | `audit.read` | `handleListAuditEvents` |
| GET | `/api/v1/audit/events/{id}` | `audit.read` | `handleGetAuditEvent` |
| GET | `/api/v1/reports` | 登录与对象范围 | `handleListReports` |
| GET | `/api/v1/reports/summary` | 登录与对象范围 | `handleReportSummary` |
| GET | `/api/v1/reports/{id}/export` | 登录与对象范围 | `handleExportReportMarkdown` |
| GET | `/api/v1/reports/{id}/content` | 登录与对象范围 | `handleGetReportContent` |
| GET | `/api/v1/reports/{id}/report` | 登录与对象范围 | `handleGetReportStructured` |
| DELETE | `/api/v1/reports/{id}` | 登录与对象范围 | `handleDeleteReport` |
| POST | `/api/v1/reports/cleanup` | 登录与对象范围 | `handleCleanupReports` |
| GET | `/api/v1/report-retention/preview` | `*` | `handleReportRetentionPreview` |
| GET | `/api/v1/report-retention/policies` | `*` | `handleReportRetentionPolicies` |
| PUT | `/api/v1/report-retention/policies` | `*` | `handleReportRetentionPolicies` |
| GET | `/api/v1/me/memories` | 登录与对象范围 | `handleDiagnosticMemories` |
| POST | `/api/v1/me/memories` | 登录与对象范围 | `handleDiagnosticMemories` |
| POST | `/api/v1/me/memories/draft` | 登录与对象范围 | `handleDiagnosticMemories` |
| PATCH | `/api/v1/me/memories/{id}` | 登录与对象范围 | `handleDiagnosticMemories` |
| DELETE | `/api/v1/me/memories/{id}` | 登录与对象范围 | `handleDiagnosticMemories` |
| GET | `/api/v1/storage/health` | `settings.read` | `handleStorageHealth` |
| GET | `/api/v1/sessions` | 会话策略与对象归属 | `handleListSessions` |
| GET | `/api/v1/sessions/models` | 会话策略与对象归属 | `handleChatModels` |
| POST | `/api/v1/sessions` | 会话策略与对象归属 | `handleCreateSession` |
| POST | `/api/v1/sessions/{id}/rename` | 会话策略与对象归属 | `handleRenameSession` |
| POST | `/api/v1/sessions/{id}/pin` | 会话策略与对象归属 | `handlePinSession` |
| DELETE | `/api/v1/sessions/{id}` | 会话策略与对象归属 | `handleDeleteSession` |
| GET | `/api/v1/sessions/{id}/stream` | 会话策略与对象归属 | `handleStream` |
| GET | `/api/v1/sessions/{id}/timeline` | 会话策略与对象归属 | `handleTimeline` |
| GET | `/api/v1/sessions/{id}/question` | 会话策略与对象归属 | `handleQuestion` |
| POST | `/api/v1/sessions/{id}/question` | 会话策略与对象归属 | `handleQuestion` |
| POST | `/api/v1/sessions/{id}/send-message` | 会话策略与对象归属 | `handleSendMessage` |
| POST | `/api/v1/sessions/{id}/approve` | 会话策略与对象归属 | `handleApprove` |
| POST | `/api/v1/sessions/{id}/cancel` | 会话策略与对象归属 | `handleCancel` |
| POST | `/api/v1/sessions/{id}/branch` | 会话策略与对象归属 | `handleBranch` |
| GET | `/api/v1/sessions/{id}/branch` | 会话策略与对象归属 | `handleBranchOrigin` |
| POST | `/api/v1/sessions/{id}/secret/reveal` | 会话策略与对象归属 | `handleRevealSecret` |

## 3. 健康与版本

| 接口 | 请求 | 成功响应 | 权限 |
|---|---|---|---|
| GET /healthz | 无 | 200，正文 ok | 公开 |
| GET /readyz | 无 | 200，正文 ok；依赖未就绪 503 | 公开 |
| GET /version | 无 | data={version,commit,date} | 公开 |

readyz 反映启动与依赖就绪，依赖错误返回安全摘要。

## 4. 身份认证与企业登录

本章路径统一带 /api/v1 前缀。浏览器登录的 Cookie 与 CSRF 约定适用于本章所有修改操作。

| 方法与路径 | 请求字段 | 成功 data 或跳转 |
|---|---|---|
| GET /auth/providers | 无 | {local,oidc,displayName} |
| POST /auth/login | username、password，均为 string | 浏览器返回 {expiresAt,user} 并设置 Cookie |
| POST /auth/logout | 无 | {logout:"ok"} 并清理会话 Cookie |
| GET /auth/me | 无 | {user,role} |
| GET /auth/access | 无 | 当前产品权限与可访问范围视图 |
| GET /auth/scope | 可选 clusterId 查询参数 | 当前目标的有效资源授权 |
| POST /auth/password | oldPassword、newPassword | {status:"ok"} |
| GET /auth/oidc/start | 无 | 302 到企业登录提供方 |
| GET /auth/oidc/callback | state、code | 成功设置登录 Cookie，303 到 /app/chat |
| GET /auth/oidc/bind | 无，需登录 | {linked,local,enabled} |
| POST /auth/oidc/bind | password | {redirect}，浏览器转入绑定流程 |
| DELETE /auth/oidc/bind | password | true，解绑失败返回 409 |
| GET /settings/auth | 无，管理员 | {provider,hasSecret,callback} |
| PATCH /settings/auth | ProviderConfig | 更新后 {provider,hasSecret,callback} |
| POST /settings/auth/test | ProviderConfig | 检查后 {provider,hasSecret,callback} |

ProviderConfig 包含 enabled:boolean、displayName:string、issuer:string、clientId:string，可选 clientSecret:string、groupsClaim:string、allowedGroups:string[]、usernameClaim:string、usernameClaimOverride:boolean。响应省略 secret 明文，hasSecret 表示保存状态。

登录失败统一返回 401，浏览器登录按来源和账号限流，超过限制返回 429。修改密码要求新密码至少 8 位且与旧密码不同，旧密码错误返回 401，无效新密码返回 400。绑定和解绑要求验证本地密码。企业登录事务限时，失效 state/code 返回认证错误。

User 的安全字段为 id、username、displayName、email、roleId、status、source、createdAt、updatedAt，具体省略项按响应。Role 为 id、name、description、permissions、createdAt、updatedAt。PasswordHash 与提供方 secret 使用受限出口。

平台 BoundRun 的 auth/scope 返回 EffectiveAccess，包括 clusterId、rules。每项规则携带 scopeType、namespaces、resourceProfile、actions、grantId、expiresAt。较早的独立授权服务视图使用 clusterId、namespaces、clusterScoped、isAdmin、canWrite、canDestroy，调用方按服务端返回结构识别，目标执行使用当前规则授权。

## 5. 用户、角色、资源授权与 Token

入口权限均为 user.manage。用户管理采用 user/operator/admin 三种内置角色，创建与更新角色必须命中目录。禁止删除、停用或降级受保护管理员及当前用户。

| 方法与路径 | 请求 | 成功 data |
|---|---|---|
| GET /users | 无 | User[]，含安全来源信息 |
| POST /users | username、password、roleId，可选 displayName、status | 201 User |
| PATCH /users/{id} | 可选 displayName、password、roleId、status | 200 User |
| DELETE /users/{id} | 无 | {deleted:"ok"} |
| GET /roles | 无 | Role[] |
| GET /grants | 无 | Grant[] |
| GET /grants/{id} | 无 | Grant |
| POST /grants | ResourceGrantRequest | 201 Grant |
| PATCH /grants/{id} | ResourceGrantRequest 的目标更新字段 | 200 Grant |
| DELETE /grants/{id} | 无 | {deleted:"ok"} |
| GET /users/{userID}/tokens | 无 | Token[] |
| POST /users/{userID}/tokens | name，可选 expiresAt | 201 {apiToken,token} |
| PATCH /users/{userID}/tokens/{id} | status | Token |
| DELETE /users/{userID}/tokens/{id} | 无 | {deleted:"ok"} |

ResourceGrantRequest 包含 userId、clusterId、scopeType、namespaces、actions、expiresAt。scopeType 为 namespace/cluster，actions 使用 read/logs/operate/destroy/exec 等服务端支持动作，动作始终绑定其目标范围。PATCH 在原记录上应用出现字段，并按完整规则重新校验。资源 read 资格包含相应 namespace 的 Secret 读取资格，具体读取仍须逐次同意。

Grant 返回 id、userId、principalType、principalId、clusterId、scopeType、namespaces、resourceProfile、actions、permissions、expiresAt、createdBy、createdAt、updatedAt。独立旧授权装配的请求使用 principalType/principalId/clusterId/namespaces/permissions/expiresAt，由该装配的授权服务处理。

Token 返回 id、userId、name、expiresAt、status、lastUsedAt、createdAt、updatedAt。创建响应仅此次交付 token 明文，后续读取为元数据。BrowserGateway 已禁用上述机器凭据管理端点，返回 501 FEATURE_NOT_ENABLED。

## 6. 集群管理与工作台

| 方法与路径 | 入口权限 | 请求 | 成功 data |
|---|---|---|---|
| POST /clusters/contexts | cluster.manage | {kubeconfig} | {current?,contexts:string[]} |
| POST /clusters/test | cluster.manage | {kubeconfig,context?} | ClusterInfo |
| POST /clusters | cluster.manage | {kubeconfig,context?,name?} | 201 Cluster |
| PATCH /clusters/{id} | cluster.manage | {kubeconfig,context?,name?,confirmServerChange?} | ClusterStatus |
| POST /clusters/{id}/check | cluster.manage | 无 | ClusterStatus |
| GET /clusters | cluster.read | 无 | Cluster[] |
| GET /clusters/{id} | cluster.read | 无 | Cluster |
| GET /clusters/current | cluster.read | 无 | ClusterStatus |
| DELETE /clusters/{id} | cluster.manage | 无 | {deleted:"ok"} |
| GET /clusters/workspace | 登录 | 无 | ClusterWorkspace |

kubeconfig 请求体上限 1 MiB。contexts 只解析 context，test 执行连接检查，create 验证后加密保存。更新前验证候选目标身份，保持逻辑 ClusterID，服务地址变化需要显式确认。目标不一致、身份未验证或未确认地址变化返回 409，失败保留原配置。服务未装配返回 501。

Cluster 包含 id、name、context、server、version、status、checkedAt、checkSummary、createdAt、updatedAt。ClusterInfo 包含 name、context、server、version、health。ClusterStatus={cluster,info}。凭据正文通过写入通道接收。

ClusterWorkspace 包含 dataSource、generatedAt、summary、items。summary 为 total/connected/failed/unchecked。items 包含 cluster、checkState、identityRecorded、access、canManage、canChat、canScan、canViewReports，checkState 为 ok/failed/unchecked/stale。当前用户可见目标与当前授权从服务端计算。

## 7. 巡检

### 7.1 发起巡检

POST /scans，入口权限 scan.execute，请求为以下白名单 DTO。

| 字段 | 类型 | 约束 |
|---|---|---|
| scope | string | cluster、namespace 或 pod |
| namespace | string | namespace/pod 范围需要目标 namespace |
| pod | string | pod 范围需要目标 Pod |
| preset | string | quick/standard/deep，默认 standard |
| format | string | json/markdown，默认 json |
| clusterId | string | 当前接口拒绝非空值，目标由服务端解析 |

请求中的连接、并发、超时、输出目录等未知字段返回 400。cluster 范围需要管理员，namespace/pod 必须在当前授权内。成功 202 data={scanId}，当前已有运行返回 409。

```json
{"scope":"namespace","namespace":"team","preset":"standard","format":"json"}
```

quick 只做快速规则检查，standard 加入模型诊断，deep 增加日志采集。实际时间上限受部署配置约束。

### 7.2 查询和取消

GET /scans/{id} 返回 ScanJob，包括 id、clusterId、status、result、error、createdAt、startedAt、endedAt、owner、scopeKind、scopeValue、stages。status 为 pending/running/succeeded/failed/cancelled。result 为 InspectionReport。stages 中每项包含 name/title/status/elapsed/progress/detail，阶段状态为 running/done/failed/skipped。

POST /scans/{id}/cancel 取消当前任务，终态返回 409。查询和取消仅允许发起人或管理员，不可见任务按 404 处理。取消向采集与模型调用传播 context，任务真正退出后释放并发槽。

## 8. 报告与保留策略

| 方法与路径 | 请求 | 成功 data / 内容 |
|---|---|---|
| GET /reports | page、page_size，可选 clusterId/kind/scanId/scopeCategory | Report 列表及 pagination |
| GET /reports/summary | 与报告列表相同筛选 | total/cluster/business/other/markdown/json/available |
| GET /reports/{id}/report | 无 | {report,schemaVersion,legacy,inspection} |
| GET /reports/{id}/content | 无 | 附件下载流或配置允许的预签名跳转 |
| GET /reports/{id}/export | 无 | Markdown 附件 |
| DELETE /reports/{id} | 无 | 删除业务引用结果 |
| POST /reports/cleanup | {ids:string[]}，上限 200 | {deleted,skipped:[{id,reason}]} |
| GET /report-retention/preview | clusterId、kind、days、minimum、intervalMinutes? | RetentionPreview |
| GET /report-retention/policies | 无 | RetentionPolicy[] |
| PUT /report-retention/policies | RetentionPolicy 输入字段和 token | 保存成功，data 可省略 |

报告查询按本人、系统报告的集群授权及管理权限过滤。scopeCategory 为 cluster/business/other，kind 使用 latest-json/latest-md。summary 统计完整可见集合。不存在或不可见返回 404，正文不可用返回 410，后端不匹配返回 409，缺结构化格式返回 415，结构化正文超过 8 MiB 返回 413。

Report 包含 id、clusterId、scanId、kind、mediaType、size、sha256、findings、createdBy、available、createdAt、scopeKind、scopeValue。列表可能补充创建者展示名。schemaVersion 标识报告格式，legacy 提示老报告缺失区块。InspectionReport 为统一巡检结果，包括 meta、summary、findings、healthScore、incidents、diagnoses、证据引用及采集质量等业务区块，具体可选字段由报告 schema 决定。证据引用采用 FindingID#EID，诊断结论从服务端报告投影获取。

报告清理只释放业务引用，附件通过后端回收流程清理。每个 id 独立鉴权和删除，skipped.reason 为 not_found/internal 等结果。导出从已归档数据渲染，保持原归档。

保留策略需要管理员。预览和保存输入包含 clusterId、kind、days、minimum、intervalMinutes，保存增加 enabled 和预览 token。days 为 1–36500，minimum 为 1–1000000，intervalMinutes 为 15/30/60/360/1440，省略按 60。预览返回 token、total、protected、eligible、excluded、potential、cutoff。token 过期或规则变化返回 409 CONFLICT。策略读取还返回 version、nextRun、lastRun、lastDeleted。

## 9. Agent 会话

### 9.1 会话管理与运行

会话 JSON 直接返回对象。owner 从认证主体确定，目标集群在创建时绑定。普通用户操作自己的会话，chat.read.all/chat.manage.all 按操作提供跨用户读取和管理。发送消息、问题答复、审批和分支创建要求会话 owner，跨用户管理动作需要成功审计。

| 方法与路径 | 请求 | 成功响应 |
|---|---|---|
| GET /sessions | 无 | SessionSummary[] |
| GET /sessions/models | 无 | ChatModel[] |
| POST /sessions | {clusterId,id?,name?} | 200 Session |
| POST /sessions/{id}/rename | {name} | 更新结果 |
| POST /sessions/{id}/pin | {pinned:boolean} | 更新结果 |
| DELETE /sessions/{id} | 无 | 删除结果，同时取消运行 |
| GET /sessions/{id}/timeline | turn_limit?、turn_id? | Snapshot |
| POST /sessions/{id}/send-message | {query,modelId?,skills?} | 202 {sessionId,turnId,protocolVersion} |
| POST /sessions/{id}/cancel | 无 | {sessionId} |
| POST /sessions/{id}/branch | {turnId}，Idempotency-Key | 201 {sessionId} |
| GET /sessions/{id}/branch | 无 | BranchOrigin 或 null |

SessionSummary 包含 id、name、state、clusterId、model、messageCount、lastModified、pinned，可选 ownerId/ownerName/token。token 为 promptTokens/completionTokens/totalTokens。Session 对象增加消息、覆盖范围、分支等持久字段。ChatModel 是当前服务端可选模型的安全视图。

send-message 请求上限 1 MiB，modelId 长度上限 256，query 不能为空，skills 为显式选择的方法论名称。浏览器无法提交权限跳过配置。同一会话已有运行返回 409。Idempotency-Key 按用户、会话、动作和内容指纹复用 turnId，相同键不同内容返回 409。缓存保留 24 小时，范围为当前进程。

timeline 的 turn_limit 默认 30，允许 1–100，turn_id 定位指定回合。Branch 请求键必需，长度 1–128，分支 ID 按用户、源会话、turnId 和键稳定生成。源会话运行中、来源回合无效等返回业务冲突。来源不可见时 GET branch 返回 null。

### 9.2 审批

POST /sessions/{id}/approve 请求如下。

```json
{"approvalId":"approval-id","choice":"yes","expectedRevision":12}
```

approvalId 为空时兼容 interactionId。普通 choice 为 yes/no/yes_and_dont_ask_again，后者受具体工具策略约束。专用 Secret 明文输入的 choice 由该交互选项定义。

成功返回 {sessionId}。API 先保存决定、执行记录与待投递事件，再通知等待中的 Agent。拒绝保存决定，批准为每个关联工具调用分别记账。expectedRevision 非零时必须匹配当前 revision，客户端应始终提交最新卡片的 revision。已回答、过期、无待确认请求及版本冲突返回 409，持久化失败返回 503，失败时不通知执行。

当前 Agent 接续执行使用 inline_approved 状态，Worker 领取 approved 状态。工具结果和执行记录同事务更新。审批目标、参数或凭据变化仍由执行前权限及绑定校验处理。明确变更遵循审批，Pod exec 低风险自动执行与受限诊断逐次审批遵循服务端完整 argv 策略。

### 9.3 用户问题

GET /sessions/{id}/question 返回 Question 或 null。Question 包含 id、session_id、turn_id、question、options、expires_at，options 每项为 id/label/impact/recommended。

POST 同路径接收 id、session_id、turn_id、status、option_id、text。status 为 selected/text/skipped。selected 必须提供有效 option_id 且 text 为空，text 必须提供 1–2000 字符且 option_id 为空，skipped 的两项均为空。成功为 {status:"accepted"}，非法字段/内容返回 400，过期、已回答或回合不符返回 409。问题答复只影响问题状态。

## 10. Secret 即时查看

POST /sessions/{id}/secret/reveal 独立校验当前身份、会话覆盖范围、集群、namespace 和 Kubernetes RBAC。请求为 {namespace,name,keys}，keys 允许 1–5 项。单 key 上限 16 KiB，总量上限 32 KiB。成功审计后返回 values，其中每项包含 value/encoding，encoding 为 utf8/base64。

响应设置 Cache-Control: no-store, private。前端值仅存内存，隐藏、切换、失焦或 60 秒后清除。聊天 SSE、历史、报告、审计与执行账使用脱敏数据。

Agent 诊断读取每次明确询问具体 Secret/key，取得同意后复核权限。ModelOnly 值仅进入当前轮模型请求，跨轮继续读取重新询问。reveal 查看动作与 Agent 诊断同意分别校验。

## 11. SSE v2

### 11.1 建立连接

GET /sessions/{id}/stream?protocol=2，携带当前身份，成功返回 text/event-stream，Cache-Control: no-store，X-Accel-Buffering: no。不支持的协议返回 426 UPGRADE_REQUIRED。

首次连接返回 stream.snapshot，续传使用 after 或 Last-Event-ID。二者同时提供时必须完全相同。游标支持数值 seq 或服务端生成的当前会话 SSE id，非法或跨会话游标返回 400。连接断开后运行继续，取消通过独立接口提交。

### 11.2 Snapshot 与事件

Snapshot 字段为 protocol_version、session_id、cursor、replay_floor、turns、items，可选 questions。turns 包含 turn_id、session_id、input、status、wait_reason、activity、error、usage、started_at、finished_at、revision，可选 context_budget 与 plan。

items 使用 type 判别 message/tool/interaction/notice，附 item_order 和对应对象。对象分别使用 message_id、part_id、tool_call_id、interaction_id、notice_id，revision 按持久事件水位更新。

| 事件 | 载荷 |
|---|---|
| turn.status | 当前回合状态、等待原因、活动、用量、上下文预算和最终消息引用 |
| message.started | message 对象 |
| message.delta | message_id、part_id、index、delta |
| message.completed | 完整 message 对象 |
| message.failed | message 对象和失败信息 |
| tool.updated | tool 对象，含 params 安全值、结果、错误和执行展示信息 |
| interaction.updated | interaction 对象，含 target/changes/checks/verification/options/status/revision |
| notice.created | notice 对象 |
| usage.updated | 回合 Token 用量 |
| plan.updated | 当前回合计划覆盖对象 |
| stream.snapshot | 一致 Snapshot |
| stream.reset_required | 重置原因及当前水位提示 |
| stream.fatal | code、message、retryable |

业务 Event 包含 protocol_version、session_id、turn_id、seq、event_type、timestamp、data。业务 seq 按 session 单调递增。客户端按 seq 去重、按对象 ID 和 revision 合并，message.delta 的 index 标识内容块增量顺序。

turn.status 为 pending/running/waiting/done/failed/canceled，wait_reason 为 question/approval/secret。activity 为 checking/generating/executing/verifying。工具状态为 started/running/succeeded/failed/denied/unknown，消息状态为 streaming/completed/failed/interrupted。

### 11.3 续传和恢复

cursor 低于 replay_floor 或超过当前 head 时发送 stream.reset_required 后重新安装快照。控制帧和心跳不占业务 seq。订阅后的事实从持久事件补齐，通知用于唤醒读取。无法可靠保存输出时停止新生成并返回 fatal。服务重启后未完成工具结果按现有恢复逻辑进入 unknown，等待核对。读取、补齐与长连接运行期重新校验当前权限。

## 12. 设置中心

GET/PATCH /settings/{group} 分别需要 settings.read/settings.write，group 为 model/skill/approval/memory/retention/mcp/ops。PATCH 为扁平键值 JSON，只更新出现的键，任一非法导致整批拒绝。

GroupView 包含 group、encryptionAvailable、items，可选 warnings。items 包含配置键、类型、可编辑状态、当前安全值及 hasValue 等元数据，具体键由服务端目录提供。敏感值 GET 回 null 与保存状态。PATCH 返回最新视图，warnings 表达部署配置覆盖等生效信息。

```json
{"enabled":true}
```

配置仅接受该 group 目录中登记的字段。密钥更新受加密能力与部署环境约束。新增键需同步服务端目录和 UI 元数据。

## 13. 模型配置与连通性检查

| 方法与路径 | 权限 | 请求 | 成功 data |
|---|---|---|---|
| GET /settings/model/profiles | settings.read | 无 | ModelProfile[] |
| POST /settings/model/profiles | settings.write | ModelProfileInput | {id} |
| PATCH /settings/model/profiles/{id} | settings.write | 完整 ModelProfileInput | {id} |
| DELETE /settings/model/profiles/{id} | settings.write | 无 | {id} |
| POST /settings/model/discover | settings.write | ModelCheckInput | {models,checkedAt} |
| POST /settings/model/probe | settings.write | ModelCheckInput | {models,checkedAt} |

ModelProfileInput 包含 name、model、endpoint、apiFormat、contextWindow、maxTokens，可选 temperature、timeoutSeconds、thinkingMode、apiKey。apiKey 省略时保留原值，切换 endpoint 且存在旧 Key 时要求重新填写或清除。读取增加 id/hasKey。当前默认问诊或巡检模型不能直接删除，返回 400。

ModelCheckInput 为 {profileId?,endpoint,apiFormat,apiKey?,model?}。apiFormat 需为 openai-chat-completions，probe 必须指定 model。检测上限 8 秒，进程内并发检测返回 429，上游失败、超时或格式错误返回 502。discover 返回去重排序的模型名，最多 200 项。probe 验证最小模型响应。

## 14. 外部 MCP 管理与独立巡检 MCP

### 14.1 Web 连接外部 MCP

以下管理端点要求管理员权限。

| 方法与路径 | 请求 | 成功 data |
|---|---|---|
| GET /settings/mcp/servers | 无 | MCPServerRow[] |
| PATCH /settings/mcp/servers | {index,name,url,enabled} 或 edit/remove 形式 | true |
| POST /settings/mcp/check | 使用已保存服务端配置 | [{index,tools,error?}] |

MCPServerRow 包含 index、name、url、transport、enabled、allow_http、allowed_tools、read_only_tools、has_headers。PATCH 中 index 必需，以 name/url 验证当前项。enabled、edit、remove 三种动作互斥。edit 包含 name/url/transport/allow_http/allowed_tools/read_only_tools 和可选 headers。headers 省略时的保留逻辑由配置服务控制。

check 要求已启用并保存 MCP 配置，超时 8 秒，并发检测返回 429。列表 index 为配置下标，检查结果 index 按 index+1 返回。外部工具调用仍经过 Agent 授权及审批规则。

### 14.2 独立 CLI MCP 服务

aopsctl mcp serve 在独立进程提供 /mcp Streamable HTTP，默认监听 127.0.0.1:8090。使用 AEGISOPS_MCP_TOKEN 作为 Bearer 身份，远程客户端通过 HTTPS 反向代理接入。该服务使用其 CLI kubeconfig/context，默认平台部署按独立服务范围管理。

| MCP tool | arguments | 结果 |
|---|---|---|
| start_inspection | scope、namespace?、pod?、preset? | {scanId,state,reasonCode?} |
| get_inspection_status | scanId | {scanId,state,reasonCode?} |
| get_inspection_report | scanId、offset? | 巡检范围、汇总、评分与 findings 分页 |

协议使用 MCP JSON-RPC 工具调用，工具 schema 由 tools/list 提供。请求上限 64 KiB，巡检服务固定关闭模型诊断与报告落盘。get_inspection_report 每页最多 10 条 finding，nextOffset 指向下一页，单页 JSON 上限 256 KiB。运行中报告返回 INSPECTION_RUNNING，过期或未知引用返回 INSPECTION_REFERENCE_UNAVAILABLE，超大页返回 INSPECTION_PAGE_TOO_LARGE。完整返回结构见产品 schema 附录。

## 15. Skill

| 方法与路径 | 权限 | 请求 | 成功 data |
|---|---|---|---|
| GET /skills | skill.read | 无 | Skill[]，普通用户只读启用项 |
| GET /skills/{name} | skill.read | 无 | Skill，不可见或不存在 404 |
| POST /skills/import | skill.manage | 原始 YAML，支持多文档 | 201 Skill[] |
| POST /skills/import-procedural | skill.manage | 原始 SKILL.md 文本 | 201 Skill[] |
| POST /skills/import-zip | skill.manage | multipart/form-data，字段 file | 201 Skill[] |
| PATCH /skills/{name}/enabled | skill.manage | {enabled:boolean} | 更新后的 Skill |

声明式 YAML 上限 1 MiB，原始文档总请求上限 2 MiB，单篇正文上限 512 KiB，ZIP 压缩上传上限 32 MiB，解压后由解析器约束总量。导入先完整解析和校验，再逐条保存。持久化阶段出现服务故障时，应重新查询条目再决定重试。

Skill 记录包含名称、spec、source、enabled 与运行元数据。第三方来源要求作者、描述和版本，内置条目禁止通过导入覆盖。启停变更影响后续工具选择与方法论召回。

## 16. 个人诊断记忆

所有端点绑定当前认证用户，响应禁止缓存。列表一次最多读取 50 条，after 使用上一页最后条目的 id，返回 DiagnosticMemory[]。

| 方法与路径 | 请求 | 成功 data |
|---|---|---|
| GET /me/memories | 可选 after | 有界记忆列表 |
| POST /me/memories/draft | {sourceSessionId,sourceTurnId} | DiagnosticMemory 草稿 |
| POST /me/memories | DiagnosticMemory 输入 | 201 DiagnosticMemory |
| PATCH /me/memories/{id} | 修改字段和 version | DiagnosticMemory |
| DELETE /me/memories/{id} | 无 | 删除结果 |

DiagnosticMemory 包含 id、sourceSessionId、sourceTurnId、requestKey、expiresAt、version、clusterId、namespace、relatedNamespaces、workload、text、unavailable。text 最多 500 个字符，relatedNamespaces 最多 10 项，expiresAt 必须晚于当前时间。保存由用户确认，draft 从当前可见来源提取安全文本。requestKey 处理重复保存，version 参与修改冲突控制。当前用户授权决定召回和读取范围。

未装配返回 501，功能关闭返回 403，配额超限返回 409 MEMORY_QUOTA，版本或请求冲突返回 409 CONFLICT，来源或范围不可见返回 404。删除使该记忆退出后续召回。

## 17. 审计

GET /audit/events 和 GET /audit/events/{id} 需要 audit.read。详情 id 为正整数，非法返回 400。

列表过滤字段为 from/to/eventType/userId/clusterId/sessionId/status/action/limit/cursor。时间按 RFC 3339，from 不得晚于 to。limit 默认 50，上限 100，cursor 为不透明 keyset 游标，顺序为 timestamp DESC、id DESC。非法条件返回 400，空结果为正常列表。

列表 data 包含安全事件与下一页游标。安全事件字段覆盖 id、timestamp、requestId、sessionId、turnId、stepId、userId/userName、clusterId/clusterName、eventType、action、operation、resourceKind/resourceName、risk、decision、approvalId、grantId、matchReason、parameterSummary、resultSummary、status。

详情返回单条安全事件及显式关联键查询的有界时间线。关联依据为 approval/grant/request/turn/session，缺少关联键时返回空时间线。存储 payload、完整命令输出和敏感参数受出口脱敏约束。

## 18. 对象存储健康

GET /storage/health 需要 settings.read，返回配置驱动及后端健康摘要。driver=off 时 200 且 status=disabled，已装配服务的健康响应保持 200，后端不可用通过 data 中的降级状态表达。未装配服务返回 501。健康接口只提供诊断元数据，附件正文由报告和产物下载接口交付。

## 19. V5 目标契约

V5 接口延续 /api/v1，在任务、运行、执行与服务拆分层增加契约。目标接口的路径与字段用于实现和验收，当前开放端点以第 2 节路由目录为准。

- 任务、共享审批、执行查询、工作台、主机、脚本、产物与任务 SSE 见[V5 对外接口契约](../architecture/V5/06-V5对外接口契约.md)。
- Runtime、Tool Executor、Runner、Gateway 的服务身份、领取、启动许可、结果提交和撤权见[V5 服务间接口契约](../architecture/V5/07-V5服务间接口契约.md)。
- 当前实施进度与验证证据见[开发计划与进度](../architecture/V5/05-v5.0.0开发计划与进度.md)。

## 20. 请求流程示例

### 20.1 浏览器会话诊断

1. GET auth/providers，选择本地或企业登录。
2. 本地登录提交用户名和密码，浏览器接收会话与 CSRF Cookie。
3. GET clusters/workspace，选择当前用户可见 clusterId。
4. POST sessions 创建会话，连接 stream?protocol=2。
5. POST send-message，携带 Idempotency-Key。
6. 收到 interaction.updated 后展示服务端目标、变更、风险和 revision。
7. POST approve，携带 approvalId、choice、expectedRevision 和 CSRF。
8. 合并 tool.updated 与 turn.status，断线按游标续传。

### 20.2 巡检与报告

1. 提交 scans 白名单请求，获得 scanId。
2. 读取 scans/{id} 的状态与阶段账，必要时提交 cancel。
3. 通过 reports?scanId=... 查询已归档产物。
4. JSON 产物通过 report 渲染，export 下载 Markdown，content 下载原文。
5. 所有读取和清理按当前用户可见范围执行。

## 21. 结构定义与契约依据

JSON 对象的可选字段以服务端序列化规则为准。核心结构定义在本节附表，复杂 InspectionReport 与 Skill spec 通过各自版本化业务结构表达。接口新增或改动需同步路由、请求 DTO、权限、响应、错误及消费端。

### ChatModel

结构定义见[config.go](../../internal/config/config.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `name` | string | 可省略 |
| `id` | string | 输出时保留 |
| `context_window` | integer | 输出时保留 |

### User

结构定义见[model.go](../../internal/store/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `username` | string | 输出时保留 |
| `displayName` | string | 可省略 |
| `roleId` | string | 可省略 |
| `status` | string | 可省略 |
| `email` | string | 可省略 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `updatedAt` | string（RFC 3339） | 输出时保留 |
| `source` | string | 可省略 |

### Role

结构定义见[model.go](../../internal/store/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `name` | string | 输出时保留 |
| `description` | string | 可省略 |
| `permissions` | array<string> | 输出时保留 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `updatedAt` | string（RFC 3339） | 输出时保留 |

### Cluster

结构定义见[model.go](../../internal/store/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `name` | string | 输出时保留 |
| `context` | string | 可省略 |
| `server` | string | 可省略 |
| `version` | string | 可省略 |
| `status` | string | 可省略 |
| `checkedAt` | string（RFC 3339） / null | 可省略 |
| `checkSummary` | string | 可省略 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `updatedAt` | string（RFC 3339） | 输出时保留 |

### Skill

结构定义见[model.go](../../internal/store/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `name` | string | 输出时保留 |
| `spec` | skills.Skill | 输出时保留 |
| `source` | string | 输出时保留 |
| `enabled` | boolean | 输出时保留 |
| `validationStatus` | string | 可省略 |
| `hitCount` | integer | 输出时保留 |
| `lastHit` | string（RFC 3339） / null | 可省略 |
| `lastValidation` | string（RFC 3339） / null | 可省略 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `updatedAt` | string（RFC 3339） | 输出时保留 |

### Info

结构定义见[model.go](../../internal/cluster/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `name` | string | 可省略 |
| `context` | string | 可省略 |
| `server` | string | 可省略 |
| `version` | string | 可省略 |
| `health` | string | 可省略 |

### StatusView

结构定义见[model.go](../../internal/cluster/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `cluster` | store.Cluster / null | 输出时保留 |
| `info` | Info | 输出时保留 |

### ContextsView

结构定义见[model.go](../../internal/cluster/model.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `current` | string | 可省略 |
| `contexts` | array<string> | 输出时保留 |

### EffectiveAccess

结构定义见[access.go](../../internal/authz/access.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `clusterId` | string | 输出时保留 |
| `rules` | array<AccessRule> | 输出时保留 |

### AccessRule

结构定义见[access.go](../../internal/authz/access.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `scopeType` | string | 输出时保留 |
| `namespaces` | array<string> | 输出时保留 |
| `resourceProfile` | string | 输出时保留 |
| `actions` | array<string> | 输出时保留 |
| `grantId` | string | 输出时保留 |
| `expiresAt` | string（RFC 3339） / null | 可省略 |

### ResourceGrantRequest

结构定义见[access.go](../../internal/authz/access.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `userId` | string | 输出时保留 |
| `clusterId` | string | 输出时保留 |
| `scopeType` | string | 输出时保留 |
| `namespaces` | array<string> | 输出时保留 |
| `actions` | array<string> | 输出时保留 |
| `expiresAt` | string（RFC 3339） / null | 输出时保留 |

### Grant

结构定义见[service.go](../../internal/authz/service.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `scopeType` | string | 输出时保留 |
| `resourceProfile` | string | 输出时保留 |
| `actions` | array<string> | 输出时保留 |
| `userId` | string | 输出时保留 |
| `id` | string | 输出时保留 |
| `principalType` | string | 输出时保留 |
| `principalId` | string | 输出时保留 |
| `clusterId` | string | 可省略 |
| `namespaces` | array<string> | 输出时保留 |
| `permissions` | array<string> | 输出时保留 |
| `expiresAt` | string（RFC 3339） / null | 可省略 |
| `createdBy` | string | 可省略 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `updatedAt` | string（RFC 3339） | 输出时保留 |

### Token

结构定义见[service.go](../../internal/authz/service.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `userId` | string | 输出时保留 |
| `name` | string | 可省略 |
| `expiresAt` | string（RFC 3339） / null | 可省略 |
| `status` | string | 可省略 |
| `lastUsedAt` | string（RFC 3339） / null | 可省略 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `updatedAt` | string（RFC 3339） | 输出时保留 |

### ReportView

结构定义见[reports.go](../../internal/service/reports.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `clusterId` | string | 可省略 |
| `scanId` | string | 可省略 |
| `kind` | string | 输出时保留 |
| `mediaType` | string | 可省略 |
| `size` | integer | 输出时保留 |
| `sha256` | string | 输出时保留 |
| `findings` | integer | 输出时保留 |
| `createdBy` | string | 输出时保留 |
| `available` | boolean | 输出时保留 |
| `createdAt` | string（RFC 3339） | 输出时保留 |
| `scopeKind` | string | 可省略 |
| `scopeValue` | string | 可省略 |

### ScanResult

结构定义见[scan_result.go](../../internal/model/scan_result.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `meta` | ScanMeta | 输出时保留 |
| `summary` | ClusterSummary | 输出时保留 |
| `findings` | array<Finding> | 输出时保留 |
| `diagnoses` | array<Diagnosis> | 输出时保留 |
| `incidents` | array<Incident> | 可省略 |
| `history` | HistoryDiff / null | 可省略 |
| `healthScore` | HealthScore | 输出时保留 |
| `components` | array<ComponentInfo> | 可省略 |
| `collectionErrors` | array<CollectionError> | 可省略 |
| `llmSummary` | LLMSummary | 输出时保留 |
| `reportPaths` | array<string> | 可省略 |
| `schemaVersion` | integer | 可省略 |
| `conclusion` | Conclusion / null | 可省略 |
| `collection` | CollectionQuality / null | 可省略 |
| `diagnosisSummary` | DiagnosisSummary / null | 可省略 |
| `stages` | array<StageRecord> | 可省略 |
| `statistics` | array<DomainHealth> | 可省略 |
| `remediation` | array<RemediationItem> | 可省略 |

### StageRecord

结构定义见[inspection.go](../../internal/model/inspection.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `name` | string | 输出时保留 |
| `title` | string | 输出时保留 |
| `status` | string | 输出时保留 |
| `detail` | string | 可省略 |
| `elapsed` | string | 可省略 |
| `millis` | integer | 输出时保留 |
| `progress` | string | 可省略 |

### ReportRetentionPolicy

结构定义见[report_retention.go](../../internal/store/report_retention.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `intervalMinutes` | integer | 输出时保留 |
| `version` | integer | 输出时保留 |
| `clusterId` | string | 输出时保留 |
| `kind` | string | 输出时保留 |
| `days` | integer | 输出时保留 |
| `minimum` | integer | 输出时保留 |
| `enabled` | boolean | 输出时保留 |
| `nextRun` | string（RFC 3339） | 输出时保留 |
| `lastRun` | string（RFC 3339） / null | 可省略 |
| `lastDeleted` | integer | 输出时保留 |

### ReportRetentionPreview

结构定义见[report_retention.go](../../internal/store/report_retention.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `token` | string | 可省略 |
| `total` | integer | 输出时保留 |
| `protected` | integer | 输出时保留 |
| `eligible` | integer | 输出时保留 |
| `excluded` | integer | 输出时保留 |
| `potential` | integer | 输出时保留 |
| `cutoff` | string（RFC 3339） | 输出时保留 |

### GroupView

结构定义见[service.go](../../internal/settings/service.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `group` | string | 输出时保留 |
| `encryptionAvailable` | boolean | 输出时保留 |
| `items` | array<Item> | 输出时保留 |
| `warnings` | array<string> | 可省略 |

### Item

结构定义见[service.go](../../internal/settings/service.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `key` | string | 输出时保留 |
| `kind` | Kind | 输出时保留 |
| `value` | JSON | 输出时保留 |
| `hasValue` | boolean | 输出时保留 |
| `sensitive` | boolean | 可省略 |
| `default` | JSON | 输出时保留 |
| `enum` | array<string> | 可省略 |
| `example` | string | 可省略 |
| `min` | number / null | 可省略 |
| `max` | number / null | 可省略 |
| `source` | string | 可省略 |
| `desc` | string | 可省略 |
| `updatedAt` | string（RFC 3339） / null | 可省略 |
| `envOverride` | string | 可省略 |
| `envOverrideTier` | string | 可省略 |

### MCPServerEdit

结构定义见[service.go](../../internal/settings/service.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `name` | string | 输出时保留 |
| `url` | string | 输出时保留 |
| `transport` | string | 输出时保留 |
| `allow_http` | boolean | 输出时保留 |
| `allowed_tools` | array<string> | 输出时保留 |
| `read_only_tools` | array<string> | 输出时保留 |
| `headers` | object / null | 可省略 |

### DiagnosticMemory

结构定义见[diagnostic_memories.go](../../internal/service/diagnostic_memories.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `sourceSessionId` | string | 可省略 |
| `sourceTurnId` | string | 可省略 |
| `requestKey` | string | 可省略 |
| `expiresAt` | string（RFC 3339） / null | 可省略 |
| `version` | string（RFC 3339） | 可省略 |
| `id` | string | 可省略 |
| `clusterId` | string | 可省略 |
| `namespace` | string | 可省略 |
| `relatedNamespaces` | array<string> | 可省略 |
| `workload` | string | 可省略 |
| `text` | string | 可省略 |
| `unavailable` | boolean | 可省略 |

### AuditListResult

结构定义见[audit_query.go](../../internal/service/audit_query.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `items` | array<AuditEventView> | 输出时保留 |
| `nextCursor` | string | 可省略 |
| `hasMore` | boolean | 输出时保留 |

### AuditDetailResult

结构定义见[audit_query.go](../../internal/service/audit_query.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `event` | AuditEventView | 输出时保留 |
| `timeline` | array<AuditEventView> | 输出时保留 |
| `timelineTruncated` | boolean | 输出时保留 |

### Event

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `protocol_version` | integer | 输出时保留 |
| `session_id` | string | 输出时保留 |
| `turn_id` | string | 可省略 |
| `seq` | integer | 输出时保留 |
| `event_type` | EventType | 输出时保留 |
| `timestamp` | string（RFC 3339） | 输出时保留 |
| `data` | JSON | 输出时保留 |

### Snapshot

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `questions` | array<QuestionSummary> | 可省略 |
| `protocol_version` | integer | 输出时保留 |
| `session_id` | string | 输出时保留 |
| `cursor` | integer | 输出时保留 |
| `turns` | array<TurnView> | 输出时保留 |
| `items` | array<Item> | 输出时保留 |
| `replay_floor` | integer | 输出时保留 |

### TurnView

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `context_budget` | ContextBudget / null | 可省略 |
| `plan` | TurnPlan / null | 可省略 |
| `turn_id` | string | 输出时保留 |
| `session_id` | string | 输出时保留 |
| `input` | string | 可省略 |
| `status` | TurnStatus | 输出时保留 |
| `wait_reason` | WaitReason | 可省略 |
| `activity` | Activity | 可省略 |
| `error` | string | 可省略 |
| `usage` | TokenUsage | 输出时保留 |
| `started_at` | string（RFC 3339） / null | 可省略 |
| `finished_at` | string（RFC 3339） / null | 可省略 |
| `revision` | integer | 输出时保留 |

### Message

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `message_id` | string | 输出时保留 |
| `turn_id` | string | 输出时保留 |
| `invocation_id` | string | 输出时保留 |
| `role` | string | 输出时保留 |
| `purpose` | MessagePurpose | 输出时保留 |
| `status` | MessageStatus | 输出时保留 |
| `parts` | array<Part> | 输出时保留 |
| `item_order` | integer | 输出时保留 |
| `revision` | integer | 输出时保留 |
| `error` | string | 可省略 |

### Part

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `part_id` | string | 输出时保留 |
| `type` | PartType | 输出时保留 |
| `text` | string | 可省略 |
| `last_index` | integer | 输出时保留 |

### ToolCall

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `result_status` | string | 可省略 |
| `contract_version` | string | 可省略 |
| `tool_call_id` | string | 输出时保留 |
| `turn_id` | string | 输出时保留 |
| `step_id` | string | 可省略 |
| `message_id` | string | 可省略 |
| `name` | string | 输出时保留 |
| `params` | string | 可省略 |
| `target_summary` | string | 可省略 |
| `approval_id` | string | 可省略 |
| `status` | ToolStatus | 输出时保留 |
| `ok` | boolean / null | 可省略 |
| `result` | string | 可省略 |
| `summary` | string | 可省略 |
| `display_type` | string | 可省略 |
| `duration_ms` | integer | 可省略 |
| `risk` | string | 可省略 |
| `command` | string | 可省略 |
| `stdout` | string | 可省略 |
| `stderr` | string | 可省略 |
| `exit_code` | integer | 可省略 |
| `error_code` | string | 可省略 |
| `error` | string | 可省略 |
| `data` | JSON | 可省略 |
| `item_order` | integer | 输出时保留 |
| `revision` | integer | 输出时保留 |
| `started_at` | string（RFC 3339） / null | 可省略 |
| `finished_at` | string（RFC 3339） / null | 可省略 |

### Interaction

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `interaction_id` | string | 输出时保留 |
| `turn_id` | string | 输出时保留 |
| `tool_call_id` | string | 可省略 |
| `tool_call_ids` | array<string> | 可省略 |
| `kind` | InteractionKind | 输出时保留 |
| `status` | InteractionStatus | 输出时保留 |
| `revision` | integer | 输出时保留 |
| `expires_at` | string（RFC 3339） / null | 可省略 |
| `title` | string | 可省略 |
| `prompt` | string | 可省略 |
| `tool` | string | 可省略 |
| `operation` | string | 可省略 |
| `risk` | string | 可省略 |
| `summary` | string | 可省略 |
| `command` | string | 可省略 |
| `options` | array<ChoiceOption> | 可省略 |
| `target` | Target / null | 可省略 |
| `changes` | array<Change> | 可省略 |
| `checks` | array<Check> | 可省略 |
| `verification` | array<string> | 可省略 |
| `secret` | boolean | 可省略 |
| `answer` | string | 可省略 |
| `item_order` | integer | 输出时保留 |
| `created_at` | string（RFC 3339） / null | 可省略 |

### Notice

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `notice_id` | string | 输出时保留 |
| `turn_id` | string | 可省略 |
| `severity` | NoticeSeverity | 输出时保留 |
| `code` | string | 输出时保留 |
| `message` | string | 输出时保留 |
| `related_id` | string | 可省略 |
| `item_order` | integer | 输出时保留 |
| `revision` | integer | 输出时保留 |
| `created_at` | string（RFC 3339） / null | 可省略 |

### Target

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `cluster` | string | 可省略 |
| `namespace` | string | 可省略 |
| `group` | string | 可省略 |
| `version` | string | 可省略 |
| `kind` | string | 可省略 |
| `name` | string | 可省略 |

### Change

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `path` | string | 输出时保留 |
| `operation` | string | 可省略 |
| `before` | JSON | 可省略 |
| `after` | JSON | 可省略 |
| `description` | string | 可省略 |

### Check

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `name` | string | 输出时保留 |
| `status` | string | 输出时保留 |
| `message` | string | 可省略 |

### ContextBudget

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `memory_ids` | array<string> | 可省略 |
| `model_id` | string | 可省略 |
| `window` | integer | 输出时保留 |
| `output_reserve` | integer | 输出时保留 |
| `input_estimate` | integer | 输出时保留 |
| `input_actual` | integer | 可省略 |
| `unavailable` | boolean | 可省略 |

### TurnPlan

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `turn_id` | string | 输出时保留 |
| `items` | array<PlanItem> | 输出时保留 |
| `revision` | integer | 输出时保留 |
| `updated_at` | string（RFC 3339） / null | 可省略 |

### PlanItem

结构定义见[contract.go](../../internal/sse/contract.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `title` | string | 输出时保留 |
| `status` | PlanItemStatus | 输出时保留 |
| `detail` | string | 可省略 |

### Question

结构定义见[decision.go](../../internal/decision/decision.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `session_id` | string | 输出时保留 |
| `turn_id` | string | 输出时保留 |
| `question` | string | 输出时保留 |
| `options` | array<Option> | 输出时保留 |
| `expires_at` | string（RFC 3339） | 输出时保留 |

### Option

结构定义见[decision.go](../../internal/decision/decision.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `label` | string | 输出时保留 |
| `impact` | string | 输出时保留 |
| `recommended` | boolean | 可省略 |

### Answer

结构定义见[decision.go](../../internal/decision/decision.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `id` | string | 输出时保留 |
| `session_id` | string | 输出时保留 |
| `turn_id` | string | 输出时保留 |
| `status` | string | 输出时保留 |
| `option_id` | string | 可省略 |
| `text` | string | 可省略 |

### inspectionStatus

结构定义见[mcp.go](../../internal/cli/mcp.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `scanId` | string | 输出时保留 |
| `state` | string | 输出时保留 |
| `reasonCode` | string | 可省略 |

### inspectionReport

结构定义见[mcp.go](../../internal/cli/mcp.go)。字段类型中的业务对象按同名结构解释。输出时保留表示 JSON 序列化规则，输入必填条件由对应端点约束。

| 字段 | 类型 | 序列化 |
|---|---|---|
| `observedScope` | model.ScanMeta | 输出时保留 |
| `summary` | model.ClusterSummary | 输出时保留 |
| `healthScore` | model.HealthScore | 输出时保留 |
| `collection` | model.CollectionQuality / null | 可省略 |
| `findings` | array<model.Finding> | 可省略 |
| `nextOffset` | integer / null | 可省略 |
