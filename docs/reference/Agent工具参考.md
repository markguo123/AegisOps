# V4 Agent 工具参考

工具是否注册由运行入口、部署配置、读取器能力与禁用列表共同决定。以下为 V4 Chat 组装的内置工具入口。授权、审批与集群 RBAC 在调用时判定。

| 注册名 | 操作与常用输入 | 约束 |
|---|---|---|
| prepare_access_request | 可选 clusterName、namespace、application、environment、team | 平台会话的本地表单草稿；仅接受当前用户明确标注的原值，不访问集群/存储，不提交申请、不签发权限，页面另行编辑和确认。受自助开关及 disabled_tools 控制 |
| get_resource、list_resources | 按已支持的 kind 查询目标或列出集合 | 资源目录约束类型与范围 |
| get_events | 按 namespace 或目标 kind、name、uid 等定位事件 | 资源读取范围 |
| get_logs | 读取目标 Pod 的容器日志 | 日志权限；旧容器日志能力受禁用配置约束 |
| get_node_usage | 查询节点资源使用 | 读取器需实现 MetricsReader |
| get_secret_info | 查询 Secret 元数据 | 普通资源读取权限 |
| get_secret_value | 读取具体 Secret/key；read 需 `expose_to_model=true` | 按需启用且逐次征求真人同意；不是执行凭据来源 |
| scan_cluster | 发起诊断扫描 | 使用绑定集群和有效范围 |
| create_resource | 传清单与 mode，apply 阶段匹配 proposal_id 或已验证清单 | 先 dry run，再按策略审批与提交 |
| kubectl | 提交命令文本 | 完整命令分类；按只读组合、普通变更或受控 Bash 分流 |
| exec_pod | namespace、pod、argv；可提供 container、timeout_seconds | 判断完整 argv。可证明只读自动执行（含 mysql/psql/redis-cli 单条只读语句）；其余逐次审批，写语句硬拒 |
| list_skills、get_skill | 查看或读取适用 Skill | 读取运行时 Skill 注册内容 |

外部 MCP 工具按配置注册，见 [MCP 接入架构](../architecture/MCP接入架构.md)。确切 schema 见 [Kubernetes 工具装配](../../internal/tools/k8s/k8s.go)、[资源目录](../../internal/tools/k8s/resource_catalog.go)、[Pod exec 定义](../../internal/tools/pod_exec.go)及 [Chat 注册入口](../../internal/service/chat.go)。
