# V4 HTTP 路由清单

基线为 main@45248fb。按服务端和会话 API 直接注册的 HTTP 路由列出，权限要求与请求定义可从对应处理器追查。

协议概念见[平台 HTTP API](平台HTTP-API.md)与 [Chat 会话 API 与事件](Chat会话API与事件.md)。具体访问策略见[平台路由权限](../../internal/server/permission.go)。

## 探针与平台入口

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/healthz` | [`s.handleHealthz`](../../internal/server/server.go#L199) |
| GET | `/readyz` | [`s.handleReadyz`](../../internal/server/server.go#L200) |
| GET | `/version` | [`s.handleVersion`](../../internal/server/server.go#L201) |

## auth

V4.1 新增目录路由：`GET /api/v1/access-catalog`（登录即可）；`GET /api/v1/clusters/{id}/access-catalog` 与 `PUT /api/v1/clusters/{id}/access-catalog`（平台管理员）。处理器见 [access_catalog.go](../../internal/server/access_catalog.go)，字段见[平台 HTTP API](平台HTTP-API.md)。

自助申请新增 `GET /api/v1/me/capabilities`、`GET /api/v1/me/access`、`POST /api/v1/access-requests`、`GET /api/v1/me/access-requests`、`GET /api/v1/me/access-requests/{id}`、`POST /api/v1/me/access-requests/{id}/actions`、`GET /api/v1/access-requests`、`GET /api/v1/access-requests/{id}`、`POST /api/v1/access-requests/{id}/decisions`、`GET /api/v1/me/access-notifications`。均需登录，处理器按本人归属或当前委派逐对象核验；见 [access_requests.go](../../internal/server/access_requests.go)。

| 方法 | 路径 | 注册入口 |
|---|---|---|
| POST | `/api/v1/auth/login` | [`s.handleLogin`](../../internal/server/server.go#L202) |
| POST | `/api/v1/auth/logout` | [`s.handleLogout`](../../internal/server/server.go#L203) |
| GET | `/api/v1/auth/me` | [`s.handleMe`](../../internal/server/server.go#L204) |
| GET | `/api/v1/auth/access` | [`s.handleAccess`](../../internal/server/server.go#L205) |
| GET | `/api/v1/auth/scope` | [`s.handleMyScope`](../../internal/server/server.go#L206) |
| POST | `/api/v1/auth/password` | [`s.handleChangePassword`](../../internal/server/server.go#L207) |

## scans

| 方法 | 路径 | 注册入口 |
|---|---|---|
| POST | `/api/v1/scans` | [`s.handleCreateScan`](../../internal/server/server.go#L208) |
| GET | `/api/v1/scans/{id}` | [`s.handleGetScan`](../../internal/server/server.go#L209) |
| POST | `/api/v1/scans/{id}/cancel` | [`s.handleCancelScan`](../../internal/server/server.go#L210) |

## clusters

| 方法 | 路径 | 注册入口 |
|---|---|---|
| POST | `/api/v1/clusters` | [`s.handleCreateCluster`](../../internal/server/server.go#L211) |
| POST | `/api/v1/clusters/test` | [`s.handleTestCluster`](../../internal/server/server.go#L212) |
| POST | `/api/v1/clusters/contexts` | [`s.handleClusterContexts`](../../internal/server/server.go#L213) |
| GET | `/api/v1/clusters/workspace` | [`s.handleClusterWorkspace`](../../internal/server/server.go#L214) |
| PATCH | `/api/v1/clusters/{id}` | [`s.handleUpdateCluster`](../../internal/server/server.go#L215) |
| POST | `/api/v1/clusters/{id}/check` | [`s.handleCheckCluster`](../../internal/server/server.go#L216) |
| GET | `/api/v1/clusters` | [`s.handleListClusters`](../../internal/server/server.go#L217) |
| GET | `/api/v1/clusters/current` | [`s.handleCurrentCluster`](../../internal/server/server.go#L218) |
| GET | `/api/v1/clusters/{id}` | [`s.handleGetCluster`](../../internal/server/server.go#L219) |
| DELETE | `/api/v1/clusters/{id}` | [`s.handleDeleteCluster`](../../internal/server/server.go#L220) |

## settings

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/settings/{group}` | [`s.handleGetSettings`](../../internal/server/server.go#L221) |
| PATCH | `/api/v1/settings/{group}` | [`s.handlePatchSettings`](../../internal/server/server.go#L222) |
| POST | `/api/v1/settings/model/{action}` | [`s.handleModelCheck`](../../internal/server/server.go#L223) |
| POST | `/api/v1/settings/mcp/check` | [`s.handleMCPCheck`](../../internal/server/server.go#L224) |
| GET | `/api/v1/settings/mcp/servers` | [`s.handleListMCPServers`](../../internal/server/server.go#L225) |
| PATCH | `/api/v1/settings/mcp/servers` | [`s.handleUpdateMCPServer`](../../internal/server/server.go#L226) |
| GET | `/api/v1/settings/model/profiles` | [`s.handleModelProfiles`](../../internal/server/server.go#L227) |
| POST | `/api/v1/settings/model/profiles` | [`s.handleModelProfiles`](../../internal/server/server.go#L228) |
| PATCH | `/api/v1/settings/model/profiles/{id}` | [`s.handleModelProfiles`](../../internal/server/server.go#L229) |
| DELETE | `/api/v1/settings/model/profiles/{id}` | [`s.handleModelProfiles`](../../internal/server/server.go#L230) |

## users

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/users` | [`s.handleListUsers`](../../internal/server/server.go#L231) |
| POST | `/api/v1/users` | [`s.handleCreateUser`](../../internal/server/server.go#L232) |
| PATCH | `/api/v1/users/{id}` | [`s.handleUpdateUser`](../../internal/server/server.go#L233) |
| DELETE | `/api/v1/users/{id}` | [`s.handleDeleteUser`](../../internal/server/server.go#L234) |
| GET | `/api/v1/users/{userID}/tokens` | [`s.handleListTokens`](../../internal/server/server.go#L241) |
| POST | `/api/v1/users/{userID}/tokens` | [`s.handleCreateToken`](../../internal/server/server.go#L242) |
| PATCH | `/api/v1/users/{userID}/tokens/{id}` | [`s.handlePatchToken`](../../internal/server/server.go#L243) |
| DELETE | `/api/v1/users/{userID}/tokens/{id}` | [`s.handleDeleteToken`](../../internal/server/server.go#L244) |

## roles

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/roles` | [`s.handleListRoles`](../../internal/server/server.go#L235) |

## grants

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/grants` | [`s.handleListGrants`](../../internal/server/server.go#L236) |
| GET | `/api/v1/grants/{id}` | [`s.handleGetGrant`](../../internal/server/server.go#L237) |
| POST | `/api/v1/grants` | [`s.handleCreateGrant`](../../internal/server/server.go#L238) |
| PATCH | `/api/v1/grants/{id}` | [`s.handleUpdateGrant`](../../internal/server/server.go#L239) |
| DELETE | `/api/v1/grants/{id}` | [`s.handleDeleteGrant`](../../internal/server/server.go#L240) |

## skills

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/skills` | [`s.handleListSkills`](../../internal/server/server.go#L245) |
| GET | `/api/v1/skills/{name}` | [`s.handleGetSkill`](../../internal/server/server.go#L246) |
| POST | `/api/v1/skills/import` | [`s.handleImportSkills`](../../internal/server/server.go#L247) |
| POST | `/api/v1/skills/import-procedural` | [`s.handleImportProceduralDocs`](../../internal/server/server.go#L248) |
| POST | `/api/v1/skills/import-zip` | [`s.handleImportProceduralZip`](../../internal/server/server.go#L249) |
| PATCH | `/api/v1/skills/{name}/enabled` | [`s.handlePatchSkillEnabled`](../../internal/server/server.go#L250) |

## audit

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/audit/events` | [`s.handleListAuditEvents`](../../internal/server/server.go#L251) |
| GET | `/api/v1/audit/events/{id}` | [`s.handleGetAuditEvent`](../../internal/server/server.go#L252) |

## reports

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/reports` | [`s.handleListReports`](../../internal/server/server.go#L253) |
| GET | `/api/v1/reports/summary` | [`s.handleReportSummary`](../../internal/server/server.go#L256) |
| GET | `/api/v1/reports/{id}/export` | [`s.handleExportReportMarkdown`](../../internal/server/server.go#L258) |
| GET | `/api/v1/reports/{id}/content` | [`s.handleGetReportContent`](../../internal/server/server.go#L259) |
| GET | `/api/v1/reports/{id}/report` | [`s.handleGetReportStructured`](../../internal/server/server.go#L260) |
| DELETE | `/api/v1/reports/{id}` | [`s.handleDeleteReport`](../../internal/server/server.go#L261) |
| POST | `/api/v1/reports/cleanup` | [`s.handleCleanupReports`](../../internal/server/server.go#L262) |

## report-retention

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/report-retention/preview` | [`s.handleReportRetentionPreview`](../../internal/server/server.go#L263) |
| GET | `/api/v1/report-retention/policies` | [`s.handleReportRetentionPolicies`](../../internal/server/server.go#L264) |
| PUT | `/api/v1/report-retention/policies` | [`s.handleReportRetentionPolicies`](../../internal/server/server.go#L265) |

## me

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/me/memories` | [`s.handleDiagnosticMemories`](../../internal/server/server.go#L266) |
| POST | `/api/v1/me/memories` | [`s.handleDiagnosticMemories`](../../internal/server/server.go#L267) |
| POST | `/api/v1/me/memories/draft` | [`s.handleDiagnosticMemories`](../../internal/server/server.go#L268) |
| PATCH | `/api/v1/me/memories/{id}` | [`s.handleDiagnosticMemories`](../../internal/server/server.go#L269) |
| DELETE | `/api/v1/me/memories/{id}` | [`s.handleDiagnosticMemories`](../../internal/server/server.go#L270) |

## storage

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/storage/health` | [`s.handleStorageHealth`](../../internal/server/server.go#L271) |

## sessions

| 方法 | 路径 | 注册入口 |
|---|---|---|
| GET | `/api/v1/sessions` | [`s.handleListSessions`](../../internal/sessionapi/server.go#L230) |
| GET | `/api/v1/sessions/models` | [`s.handleChatModels`](../../internal/sessionapi/server.go#L231) |
| POST | `/api/v1/sessions` | [`s.handleCreateSession`](../../internal/sessionapi/server.go#L232) |
| POST | `/api/v1/sessions/{id}/rename` | [`s.handleRenameSession`](../../internal/sessionapi/server.go#L233) |
| POST | `/api/v1/sessions/{id}/pin` | [`s.handlePinSession`](../../internal/sessionapi/server.go#L234) |
| DELETE | `/api/v1/sessions/{id}` | [`s.handleDeleteSession`](../../internal/sessionapi/server.go#L235) |
| GET | `/api/v1/sessions/{id}/stream` | [`s.handleStream`](../../internal/sessionapi/server.go#L236) |
| GET | `/api/v1/sessions/{id}/timeline` | [`s.handleTimeline`](../../internal/sessionapi/server.go#L237) |
| GET | `/api/v1/sessions/{id}/question` | [`s.handleQuestion`](../../internal/sessionapi/server.go#L238) |
| POST | `/api/v1/sessions/{id}/question` | [`s.handleQuestion`](../../internal/sessionapi/server.go#L239) |
| POST | `/api/v1/sessions/{id}/send-message` | [`s.handleSendMessage`](../../internal/sessionapi/server.go#L240) |
| POST | `/api/v1/sessions/{id}/approve` | [`s.handleApprove`](../../internal/sessionapi/server.go#L241) |
| POST | `/api/v1/sessions/{id}/cancel` | [`s.handleCancel`](../../internal/sessionapi/server.go#L242) |
| POST | `/api/v1/sessions/{id}/branch` | [`s.handleBranch`](../../internal/sessionapi/server.go#L243) |
| GET | `/api/v1/sessions/{id}/branch` | [`s.handleBranchOrigin`](../../internal/sessionapi/server.go#L244) |
| POST | `/api/v1/sessions/{id}/environment-summary` | [会话环境摘要](../../internal/sessionapi/environment_summary.go) |
| POST | `/api/v1/sessions/{id}/secret/reveal` | [`s.handleRevealSecret`](../../internal/sessionapi/server.go#L245) |
