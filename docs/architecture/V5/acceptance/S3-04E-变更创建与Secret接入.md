# S3-04E 变更、创建与 Secret 接入记录

候选为 DEV-v5.0.0、HEAD `4f9f47b` 加既有及本轮未提交工作区。04C/04D 等接手差异全部保留。本轮未提交或推送。用户批准逐请求执行账和当轮 Secret 专用交付补充；用户随后要求快速完成、不做大量验证，最终验收统一在 04F。

## 实现范围

- E1 共用 Agent 工具循环，移除新回合的 Deployment 前置模型选路，保留旧检查点。普通变更先经 Gateway 强制服务端 dry-run，冻结有限实际请求，逐次本人审批、逐请求重新授权和单次派发，按顺序执行。已有 scale/exec 机制继续复用。拒绝不绕道，未知结果保留安全回执并阻断后续写。
- E2 持久创建提案、现有 manifestx/CodeGuard、dry-run、本人确认、原子 POST、回读及可选 Verify。Secret 模板只允许占位符，Gateway 内物化；$ASK 用既有密码卡输入、现有 Cipher 加密绑定，输入未完成只等待无副作用的就绪探测。
- E3 安全元数据、逐 key 同意、当前 Runtime 公钥单次交付、Gateway 受信密文记录、当前进程内存解封、紧接着一次模型请求的 ModelOnly，后续消息和所有非模型出口精确值脱敏。独立 reveal 走 Gateway 短时单次 ticket，复核原 Web 会话与范围，审计成功后返回无缓存专用响应。

## 已执行的局部检查

| 范围 | 结果 |
|---|---|
| 通用循环与初版变更接入后的 agent/agentruntime/executor 局部回归 | 当时通过；不作为最终候选全量回归 |
| 中途受影响包局部回归 | agent、agentruntime、cmdplan、executor、executionworker、executioncontrol、controlapi、controlclient、gatewayresolver、k8sgateway、sessionapi、tools 及 tools/k8s 当时通过；store 与架构检查出现下述失败 |
| 修复后的逐请求执行账、架构守护与平台暂停定向用例 | 通过 |
| TestContinuationSecretIsOnlyInNextModelRequest、TestContinuationUnknownWriteBlocksFurtherMutation、sealed delivery 与目标越界反例 | 通过 |
| 最终编译与差异检查 | go build ./...、git diff --check 通过；未启动全量测试或 vet |
| TestRuntime04ESQLite | 最终一次通过。本地 SQLite + 模拟 Kubernetes API + 本地 mTLS；实际 kubectl 二进制只访问模拟目标 |

TestRuntime04ESQLite 覆盖受控 annotate 的服务端 dry-run 与一次实际 PATCH、ConfigMap 创建、Secret 元数据、两 key 独立同意且接收通道未注册前零读取、密文单次消费及重放拒绝、$ASK/$GENERATE 创建、独立 reveal 和 ticket 重放拒绝。用例采用合成数据，无业务集群写入。普通对象存在竞态由原子 POST 保证，本次冒烟未单独模拟竞态；就绪等待的完整策略、全链路故障矩阵和浏览器交互不在本次已验范围。

## 失败与修复记录

1. 首次编辑脚本使用系统默认文本编码读取中文 Go 文件失败，未写入文件；改用 UTF-8 后继续。
2. 局部回归的逐请求账测试将目标租期设得长于执行租约，触发拒绝；修正夹具租期。架构检查把字符串 Replace 方法识别为写调用，改为明确的后缀处理后定向通过。
3. 新冒烟夹具错误地把多个动作合入单个 Coverage 目标，现有 Limit 规则不接受；改为原有单 read 目标，operate 仍取当前授权，不改变权限实现。
4. 首次原生操作冒烟出现写请求 HTTP 502、结果 unknown，链路停止且未重发；后续本地重跑通过。未证明该瞬时故障的根因，04F 保留超时/断流/未知结果故障矩阵，不能把重跑通过当作故障根因已解释。
5. Secret 诊断已确认成功但 Goal 状态未置为工具完成，结果进入 needs_review；修正为已完成的诊断回执，不表示用户业务目标恢复。
6. 普通脱敏回执会遮蔽 Secret 创建模板的敏感键，导致 apply 指纹不一致；API 改为从已冻结且经策略校验的占位符清单构造该模板，不还原普通脱敏文本，更不恢复真实值。最终包含 Secret 创建的冒烟通过。

## 04F 统一验收

本记录只表示已实现并有最小局部证据。全量 go test ./...、go vet ./...、隔离 MySQL 集成、真实集群、真实模型、实际部署、浏览器密码输入与明文清除、逐请求组合及所有拒绝/撤权/换代/故障恢复反例统一在 04F。中途局部回归不等同于最终候选的完整回归。保留 A–D 历史缺口与发布门禁。
