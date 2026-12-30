# S3-04F SSE 缺失：定位与接续

## 当前状态

用户要求暂停并交接。**SSE 故障仅完成定位与失败复现，尚未修复、提交产品代码或部署新版本。S3-04 / 1.5 不关闭，人工功能验收暂停。**

- 分支：`DEV-v5.0.0`。开始排查时 HEAD 为 `aad02e5`，产品代码基线为 `363af24`。
- 实际验收环境仍运行 `v5.0.0-s304f-363af24`。此前五组件全部就绪，原 NodePort 和 S3 继续使用，普通真实问答与同键发送幂等已复测通过。
- 用户随后发现：普通/集群问答只出现最终整段答案，没有流式正文与过程。这是新的阻塞项，不能用此前“有最终回答”的冒烟替代 SSE 验收。
- 所有候选代码已在本地和测试机同步，尚未推送 GitHub。此前部署、全量 MySQL 首次失败及修复证据见 [04F 总记录](S3-04F-退役收尾与验收交接.md)。

## 已确认的直接原因

1. `internal/agentruntime/general.go` 的 `GeneralEngine.Resume` 构造 `agent.Options` 时未挂接 `Flow`。生产 Runtime 因此没有把 Agent 的语义过程送入输出链路。
2. `GeneralEngine.finishChat` 只在生成结束后调用 `WriteChatCheckpoint`，提交一段完整 `RuntimeChatText`。这解释了“最终答案能看到，但生成过程没有”。
3. `internal/controlapi/runtime_client.go` 已有 `PublishDelta`，API 的 `runtime_stream.go` 已校验持有者、代次、租约并扇出 transient delta；但当前 GeneralEngine 没有调用它。不能仅手工调用该接口通过，就认定生产流式已接通。
4. 当前检查点协议只有 `chatText`，对应 `internal/store/runtime_chat_checkpoint.go` 的文本锚/最终正文。工具、公开 commentary、notice 等完整语义过程如何沿用既有事实源提交，仍须补齐。

本轮没有证据表明 Nginx 缓冲是直接根因。不要先改代理配置、恢复旧 HTTP inline Chat 或加一个前端假进度条。

## 工作区与复现

保留了一个**未跟踪、未提交**的回归文件：

`internal/agentruntime/general_stream_test.go`

其中 `TestGeneralRuntimeStreamsBeforeModelCompletes` 使用真实本地 HTTP SSE 模型夹具：先发送并 flush 一段正文，等待 Runtime 的第一条增量，再允许模型结束；检查 Runtime 在模型结束前产生瞬态增量和持久消息锚。

```powershell
go test ./internal/agentruntime -run '^TestGeneralRuntimeStreamsBeforeModelCompletes$' -count=1
```

实际结果：失败，约 2 秒，提示：

```text
Runtime only delivered final text; live deltas and durable progress were absent
```

测试 fake 中的 `WriteChatEventsCheckpoint` 是拟议的接线 seam，**不是已经存在或已经裁决的生产协议**。后续可按最终实现调整 seam，必须保留“模型尚未结束时已收到真实正文增量”的验收条件。

曾开始向 `internal/store/goal_versions.go` 添加 ChatEvents 草稿，但未完成；交接前已撤回，只撤回本轮自己的改动。没有遗留缺 import 或缺函数的半成品。撤回后 `go build ./...` 实际通过。上述回归测试仍按预期失败，不记通过。

## 接续约束与最小验证

1. 先读 02、07、15 的实时流/持久流和恢复契约，再决定最小接线。涉及协议补字段时同步服务两端、设计说明和反例。当前尚未确定最终实现方案，不把本轮草稿当成架构裁决。
2. 复用 Agent.Flow、现有 transient PublishDelta、检查点、chat_items/chat_events 与 service/chatflow 的安全处理；API 独占事实写入，Runtime 不接数据库。不得另建执行账、审批通道或并行会话事实源。
3. 正文增量走实时通道，稳定 message/part ID 与连续 index 绑定持久锚；有界合批保存阶段正文，刷新恢复可读。不能逐 token 写数据库，也不能把最终文本切片后伪装成流式。
4. 覆盖工具开始/结果、公开 commentary、等待/取消/终态。审批仍使用 API 已有持久交互与执行事实，不能让过程事件伪造批准、执行许可或执行结果。
5. **不要把模型私有推理作为“过程”转发。** Agent 当前 Flow 可能包含 reasoning part；接线必须依现行工程总则过滤私有推理，保留用户可见正文、工具进度和安全状态。
6. 保留 Secret 精确值与跨 chunk 脱敏；ModelOnly 不得因新增 SSE 路径进入浏览器、持久过程、检查点或后续模型历史。租约失效、旧持有者、跨 run/turn/session、取消后的增量与持久写入必须拒绝。
7. 恢复/等待会涉及检查点 cursor；不能仅增加流式写入却仍用旧 cursor 完成/等待。完成正文与最终恢复状态不能产生窗口，导致重启后重复回答或重派发工具。
8. 测试至少包括：上述复现；持久锚先于 delta；真正 HTTP 会话订阅 + mTLS Runtime + SSE 模型夹具端到端；工具过程；刷新/重启恢复；断流、旧代次和取消；Secret 不泄漏。局部验证按 05 的失败后受影响路径复测规则，不机械重复全量 MySQL。
9. 修复后用原 NodePort 订阅真实 Chat SSE 验证：结束前收到正文/工具事件，结束只出现一份完整答案，刷新后正文和过程存在。不能仅检查 `/send-message` 202 或最终历史非空。

## 环境交接

- 用户已手工处理模型域名的内网解析，真实模型问答恢复。
- 用户明确：DNS/hostAliases 是环境配置，**不要写入产品默认 Deployment/Chart，也不要新增环境专用安装参数**。本轮此前尝试的 DNS 模板和 VALUES_FILE 改动均已撤回，没有提交。
- 后续升级不要覆盖用户的现场配置；升级后只读核对 API 与 Runtime 的解析是否仍生效，必要时由用户手工恢复。
- 不重置数据库、平台账号、加密密钥或 S3。凭据仅使用授权私有配置或当前用户会话，不复制进交接文档。当前没有本轮仍在运行的测试服务或部署进程。
