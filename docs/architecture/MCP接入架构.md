# MCP 接入架构

> 本页取代：[32-方案-双向MCP接入](../archive/32-方案-双向MCP接入.md)。原稿细节仍有效。

适用 V4 main@45248fb。当前包含两个方向，各有独立的运行身份与数据边界。

| 方向 | 运行入口 | 对端与权限 |
|---|---|---|
| Web Agent 调用外部工具 | Backend 内的远程 MCP 客户端 | 连接管理员配置的 Server。工具发现和使用受平台资格、开关与审批约束 |
| 外部客户端发起 AegisOps 巡检 | 独立 aopsctl mcp serve | 客户端向专用端点提供 Bearer Token。服务按启动配置访问 Kubernetes |

## Web Agent 接入外部工具

远程客户端在配置的地址使用 Streamable HTTP 或 SSE 连接，发现工具后通过适配器向 Agent 注册。运行时按外部 MCP 域处理调用。外部工具提供的只读提示用于描述能力，调用仍走平台审批与授权。客户端限制请求来源并控制重定向，以约束配置请求头的传递。

依据见[远程客户端](../../internal/mcp/remote.go)、[工具适配器](../../internal/mcp/adapter.go)和[能力检查](../../internal/tools/capability.go)。

## 独立巡检 MCP

CLI 单独运行，默认监听 127.0.0.1:8090 的 /mcp。监听地址限回环，远程访问通过 HTTPS 反代。服务端要求 AEGISOPS_MCP_TOKEN，目标 kubeconfig 和 context 由启动参数或配置提供。默认平台部署不暴露该独立端点。

| 工具 | 作用 |
|---|---|
| start_inspection | 启动异步巡检 |
| get_inspection_status | 按任务标识查询进度 |
| get_inspection_report | 读取摘要及分页发现 |

此入口复用巡检引擎，并关闭模型增强和本地报告落盘。任务由独立进程管理。Token 管理和 Kubernetes 身份配置分别对应 HTTP 入口及目标集群权限。

依据见[启动与工具注册](../../internal/cli/mcp.go)及[接口测试](../../internal/cli/mcp_test.go)。
