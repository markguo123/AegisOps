# S3-04F kubectl 修复与部署交接

## 当前结论

本轮已确认缺陷完成代码修复。线上尚未部署，S3-04F 保持待验。
线上原报告中的 UPSTREAM_DENIED 不能独立证明目标集群 RBAC 拒绝。应结合 Gateway 与执行回执重新核实。

## 修复内容

- Kubernetes timeout 使用 Duration 格式解析，接受 32s、1m、500ms，保持 60 秒上限及原整数兼容。秒数类型参数继续使用整数解析。
- 指定名称的 Namespace 路径正确识别为集群级资源，namespace 内资源路径仍按原规则处理。
- 平台 TARGET_ACCESS_DENIED、SCOPE_DENIED 及 Gateway 已知绑定拒绝识别为平台范围拒绝，保留上游 Forbidden 分类。
- 流式测试按当前持久化消息接口验证，模型等待 streaming 文本检查点后才完成，超时明确失败。

## 验证证据与边界

timeout 和 Namespace 两项回归先失败后通过。
新增 TestKubectlBinaryFrozenReads 使用真实 kubectl、Executor 和冻结请求集，对隔离模拟 API 执行 Namespace 列表、指定名称 Namespace、default Pod 列表，退出码均为零且资源端点实际收到请求。
本地 kubectl 为 v1.28.4，测试不代表部署镜像内版本或远端 Gateway 已验证。缺少二进制时测试显式跳过。
此前全量 go test ./...、go vet ./... 通过。接续最终结果见下方。
原开发计划冲突已保留两侧阶段记录并补充当前状态，未丢弃历史验收证据。

## 用户部署后验收

1. 记录实际提交、镜像标签与镜像内 kubectl 版本，确认五组件来自同一候选版本。
2. 使用原有授权身份执行 namespaces、namespace default、nodes、default pods、pods -A、deployments、services、events 只读查询。
3. 覆盖标签和字段选择器、分页、指定名称资源，对照同身份同范围结构化工具结果。
4. 确认真实越权请求仍拒绝，Secret 直读仍禁止，未发生工具改道绕过拒绝。
5. 失败时核对脱敏 invocation、参数、退出码与拒绝阶段，禁止单凭 UPSTREAM_DENIED 扩大 RBAC。
6. 检查模型完成前有可见文本，工具过程及最终结论完整。
7. 线上证据回填原复测报告后，由负责人判定是否关闭验收。

本轮未新增权限、审批例外或部署依赖。未执行线上操作。
最终首轮全量测试出现 TestRuntime04ESQLite 原生 apply HTTP 502 / SUBMISSION_UNKNOWN，单独复测通过。保留首次失败，不将其认定为已修复；全量复测继续核对。go vet ./... 与 git diff --check 通过。
最终全量复测 go test ./... 通过。首次 apply 502 属于未稳定复现的风险，部署验收时继续观察，未声明已根治。
