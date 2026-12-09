# Secret 诊断与明文展示

> 本页取代：[19-方案-Agent执行与Secret按需诊断](../archive/19-方案-Agent执行与Secret按需诊断-四期.md)、[31-方案-Agent跨轮续查与Secret诊断交互优化](../archive/31-方案-Agent跨轮续查与Secret诊断交互优化.md)。原稿细节仍有效。

适用 V4 main@45248fb。访问资格来自平台 namespace 资源读取授权，纯报告权限不产生此资格。管理员可在已接入集群范围内发起读取。实际集群读取始终受 Kubernetes RBAC 约束。

| 入口 | 请求和授权 | 数据去向 |
|---|---|---|
| 元数据查询 | 普通资源读权限 | 元数据 |
| Agent 诊断读取 | 启用按需读取，针对具体 Secret/key 逐次询问。用户同意后重新校验权限与目标再读取 | 明文经 ModelOnly 进入当轮模型请求 |
| 用户主动显示明文 | 通过独立 POST 请求重新校验身份、会话范围、目标和集群访问，审计成功才返回 | 禁止缓存，浏览器组件仅临时保存 |

权限不足时直接拒绝，审批只能表明用户同意。旧 auto 配置继续接收，诊断读取仍逐次征求同意。批量批准、会话缓存和跳过权限均不满足此要求。

诊断明文在聊天 SSE、历史、报告和审计出口脱敏。用户主动显示时，专用响应可以包含明文。界面隐藏、失焦或 60 秒超时后清除显示值。审计记录目标、键和处理结果。

实现入口见[读取工具](../../internal/tools/k8s/secret_value.go)、[同意流程测试](../../internal/agent/secret_scope_consent_test.go)、[专用接口](../../internal/sessionapi/secret.go)和[前端组件](../../web/src/components/chat/SecretReveal.vue)。适用规则见[项目规范](../../AGENTS.md)。
