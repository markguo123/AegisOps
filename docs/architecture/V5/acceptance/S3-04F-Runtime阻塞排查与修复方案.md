# S3-04F Runtime 阻塞排查与修复方案

2026-12-31 · DEV-v5.0.0 · c22dc51 · 架构交接给 GPT-6.1 Sol。P0，1.5 保持开放。本文只交付诊断和复现，生产修复、部署与验收尚未执行。基线见[线上报告](S3-04F-线上验收测试报告.md)及[历次修复](S3-04F-过程展示修复.md)。保留已有工作区改动。

## 1. 现场事实与证据边界

只读检查验收集群 Pod、目标 MySQL 的 task_runs、run_checkpoints、chat_events、executions、execution_permits、execution_results、gateway_requests 和 api_idempotency。以下均为 UTC，定位对象见线上报告 §3.4。不同查询取样时刻略有差异。

| 时间 | 事实 | 意义 |
|---|---|---|
| 02:52:54 | cluster run 创建 | 创建时间不能用作本次领取起点 |
| 03:16:09 | 当前唯一 Runtime Pod 启动，检查时重启 0 次 | 该 run 创建早于本次发布，需测带积压升级 |
| 03:16:19–20 | kubectl 卡先 denied，随后另一次 failed。后者对应 v3 auto_read get，许可已消费，03:16:20.161 首份结果 confirmed=false | 工具卡失败与执行账未确认需分别解释 |
| 03:16:22.548 | 最后事件 seq 56 为 scan_cluster running，最后检查点 cursor 10，仅 displayProgress 与 call | 整个 run 只有前一笔 kubectl 执行。未发现 scan 执行记录，不能说扫描已到集群 |
| 06:37:04 | run 仍 running，generation=1，revision=614，lease_until 06:37:32，budget_used=0。3 条 pending，最早 03:18:24 | 排除同一 run 多代反复领取。业务进展停滞逾 3 小时，仍有续租。预算字段不能证明没有消耗 |
| 后续取样 | 同一执行、同一 dispatch 有 1 条未确认结果和 298 条 cannot_determine 核对。未见关联 gateway_requests，permit.forwarded_at 为空 | 重复核对已证实，无重复派发证据。缺少转发记录不能证明从未访问目标 |

**根因分层**　全局阻塞由单实例同步领取与独立续租放大，代码和现场均支持。单回合存在确定可复现的通道阻塞，精确匹配最后事件与无后续执行的现象，列为首要触发假设。未取得故障进程栈、真实分片数或每次提议的失败轨迹，不能将本地栈称为线上实锤。另有执行核对循环，不能用它解释所有聊天停顿。登录失败、旧副本 schema 差异分开处理。

## 2. 可直接复现的 P0

1. internal/agent/agent.go:208,459–470 建立容量 64 的 Output。Emit 满时跳过，EmitCritical 无条件发送，无法感知取消。internal/agent/loop.go:752 每个可见 reasoning delta 都会 Emit，工具请求、结果和部分错误用 EmitCritical。
2. internal/service/chat.go:957–989 有转发和关闭。internal/agentruntime/general.go:322–338 只装配 Flow，直接同步 ag.Chat，没有 Output 消费者。两个出口彼此独立。loop.go:446 先发布 running，再在 :476 进入 executeTool，:1363 发送关键消息，之后才会走 scopeCheck 和工具 Execute。缓冲满时，卡片已出现，提议尚未发出。即使 Agent 超时、用户取消或失租也不能唤醒该发送。结果发送 :627 和错误发送 :300/:336 也要覆盖。
3. internal/agentruntime/runner.go:50–151 同步 Poll，独立 renew。Resume 不返回就不再领取，failChat 不会触发。internal/agentruntime/deployment.go:95 的两分钟等待只覆盖提议后的轮询，无法约束上述阻塞。

附[可执行反例](S3-04F-output-probe.go.txt)。仓库根目录 PowerShell 运行，无需模型凭据或数据库，不改源码。

~~~powershell
$fixture = (Resolve-Path 'docs/architecture/V5/acceptance/S3-04F-output-probe.go.txt').Path
$target = Join-Path $PWD 'internal/agentruntime/solprobe_test.go'
$overlay = [IO.Path]::GetTempFileName()
try {
    [IO.File]::WriteAllText($overlay, (@{Replace=@{$target=$fixture}} | ConvertTo-Json))
    go test -overlay $overlay ./internal/agentruntime -run '^TestSolProbe$' -v -count=1
} finally {
    Remove-Item -LiteralPath $overlay
}
~~~

本地实测用真实 GeneralEngine.Resume、模拟 SSE 模型及返回 403 的模拟控制端。1 分片发出 1 次提议，模型第二轮给出结论。80 分片发出 0 次提议，1 秒父上下文超时，1.5 秒仍阻塞，栈为 chan send → EmitCritical:470 → executeTool:1363 → Chat:476 → Resume:338。只在临时 overlay 启动消费并在 Chat 返回后关闭、等待退出，两组连续两轮均各有 1 次提议、2 次模型调用并结束。此处成功指回合有结论，工具仍被拒绝。探针用于独立测试进程，基线故意失败并留下阻塞协程直至进程退出。正式测试改用同步信号与可控清理。

## 3. Sol 实施顺序与边界

### A. 先修消息出口，单独提交验证

- 优先在 agent.Options 增加显式仅 Flow 模式，零值保持现有 CLI 和其他消费者语义。仅在 Runtime 有有效 Flow 时使用。集中处理 Emit 与 EmitCritical，核实 prepareMessage 及所有直接 Output 使用。也可沿用 service 的生命周期管理，但须覆盖异常退出、取消、递归恢复，消费者不得早于生产者退出。不可增大缓冲掩盖问题、全局丢关键消息或把原始 Output 转发到 SSE。
- 逐项核对工具请求、结果、错误、审批和终态均由现有 Flow、检查点或执行账交付，禁止重复卡片和推理明文外泄。反例扩展到多轮累计填满、工具结果和错误路径、取消、正常 CLI 消费。真实流量用脱敏计数确认，禁止记录模型分片内容。

### B. 限制故障影响，保留执行权约束

- internal/cli/agent_runtime.go:60–67 当前复用一个 GeneralEngine。先将 tool_identity.go:91 的 callParams 限定于单 run 生命周期，同一次恢复沿用同一冲突语义，跨进程冲突以 API 执行账为准。当前键只有模型调用 ID、分支、序号，跨 run 同 ID 不同参数会误拒，且 map 不清理。不要复制已使用的 mutex。测试同 run 冲突和不同 run 同 ID，并跑 race。
- 复用 Runner.Poll、Control API 和 store/task_v20.go:229 的事务领取与代次校验。单实例有界多槽，至少验证两个独立会话。先拿容量再领取。复核 session 互斥和用户配额的事务约束。普通槽共用 chat 能力，保留交互容量时可复用已有 agent.general.v1 领取过滤，须核实技能和会话范围并验证 cluster 也不会饿死。不要无限启动 goroutine。队列饱和显示等待、可取消、有期限。记录领取等待和可用槽数。
- 业务执行与租约控制分开。设置跨 Resume 的执行截止和独立有限收口窗口。general.go:187,346 的继续执行不能重置总预算，审批等待持久化并释放领取，恢复扣除已用执行时间。失租旧代禁止写入。取消优先，超时依回合契约给部分结论。不可直接用已过期 ctx 调 failChat。不得靠抛弃仍在执行的 goroutine 释放容量。若需跨恢复新增持久字段，同步 07/08 及迁移测试。
- 加入脱敏阶段日志，区分领取、模型、关键消息、提议、回执、检查点和完成。记录 run 关联、代次、游标、最后进展时间、阶段耗时和安全原因码。续租成功不能刷新业务进展。无进展告警与合法长请求等待区分，避免自动重派。

### C. 独立修复 kubectl 未确认与无界核对

- internal/executionworker/kubectl_read.go:171 逐段定位解码、Gateway 配置、Prepare、Authorize、Run；worker.go:338 的 makeResult 将派发错误归为未确认，现场无法反推出具体错误。补安全阶段码和模拟失败，再用候选镜像核查 kubectl 可执行性、临时目录、请求集匹配、TLS、Gateway 和 RBAC。不得用无证据的路由修改试错。
- 核查 internal/agentruntime/kubectl_read.go:60–80 对无回执及未确认的处理，区分确定失败、权限边界和未知，未知保留原执行身份。核对工具调用 ID 与 execution 的关联，禁止把未确认投影为已确认失败。
- internal/store/execution_v19.go:85 将过期 needs_review 再次纳入领取；executionworker/worker.go:297 缺少有效观测时回 cannot_determine；store/execution_reconciliation_v19.go:86–94 每代插入新结果且保持可再次领取。按执行身份持久化有界退避与人工待核对条件。先核实已有字段和历史兼容，区分首次恢复与已核对仍未知。相同无新证据的后台轮询必须停止，保留人工复核、新证据恢复和原审计，禁止删除历史、伪造成功或重新派发。测试跨副本及重启后仍有界。

## 4. 放行与存量处置

1. A 的探针先红后绿。B 用隔离 MySQL、实际 Runner.Run 与可控模型，卡住 A 会话，B 在 A 释放前完成领取、首字、终态。再测两个 cluster、同会话竞争、满载排队取消、失租、进程重启、超时、审批恢复。证明无重复派发、无空白回合、无泄漏。C 测首次未确认、重复无新证据、人工核对及历史 ledger。
2. 升级前保留脱敏时间线。仅展示检查点的旧任务重领按 general.go:67 安全收口，不能重放原问题或工具。验证旧代提交被拒、pending 被正常处理、历史 unknown 仍可核对。禁止直接改库清状态。本轮未操作存量任务。
3. 开发方完成定向测试、可用环境下 race、全量 go test ./... 和 go vet ./...、隔离 MySQL、相关前端回归。候选镜像先做浏览器登录、真实模型长短会话并行、真实集群只读及审批恢复冒烟。记录镜像、领取代次、首字、结束时间、核对次数及未验项。上述通过再交 DSH 按原矩阵验收，禁止用单个探针代替整体验收。

## 2026-12-31 P0 快速修复

已实现 A。Agent.Options 新增 FlowOnly，仅有有效 Flow 时关闭旧 Output 消息出口。Runtime 显式启用，过程、工具与结论沿用 Flow 和检查点。CLI 默认及缺少 Flow 时继续旧消息交付。无需启动额外消费协程。补充 Flow-only 多次关键发送、旧模式兼容以及真实 GeneralEngine 的 1/80 分片工具派发测试。原始基线反例已失败，修复后反例连续十次通过，agent、agentruntime、service、controlapi、controlclient 测试通过。全量测试与 vet 结果随后记录。

此次仅交付 P0 快速修复。B 的多槽调度、跨恢复预算及调用摘要隔离，C 的首个 kubectl 未确认和核对退避均未实施，不得标记整体整改完成。升级须重建包含 Agent Runtime 的后端镜像并替换旧 Runtime 进程，单换 Web 无效。旧进程中已经阻塞的协程不会因文件更新恢复。按现有领取代次、展示检查点恢复与安全收口机制处理存量，不重放工具。发布后先验证旧任务结束、新建 general 首字及终态、cluster 工具过程和取消，再复核原验收矩阵。仍保持 1.5 未关闭。

最终验证补充：go test ./... 和 go vet ./... 均通过，未注入 MySQL DSN。隔离 MySQL、真实模型与集群验收本轮未运行。

## 后续整改实施更新

已实现有界执行槽与普通聊天保留容量，配置 agent.runtime_concurrency 默认 4。每个领取上下文独享调用摘要及计时状态。累计有效毫秒随过程与审批检查点保存，递归继续不重置预算，审批等待不计时，失租权威检查保持。预算耗尽从权威检查点有限收口。已执行 SQLite 真实 Control API、多会话和持久化正文/终态验证，同时覆盖工具调用 ID 跨回合隔离和审批预算持久化。

已将未确认 kubectl 回执投影为 SUBMISSION_UNKNOWN，首次派发的安全 failureStage 留在原结果中。首次未确认的具体环境故障尚未从旧证据确定，阶段码用于新版本定位，不能宣称原始故障原因已修复。自动恢复在一次 cannot_determine 核对后停止重复领取，跨重启依据原 execution_results 判断，不删除历史、不重派、不伪造完成。原始未知与核对事实继续保留。

此实现选择一次核对后保留待核对状态，未增加新的后台退避队列。正常首次恢复、历史未知账本读取及人工核对边界继续沿用既有机制。目标库无需迁移。部署需重建后端，更新 API、Runtime 与 Tool Executor 才能覆盖领取过滤、并发和结果诊断。旧 Runtime 必须替换，纯展示检查点恢复安全结束，原未知执行保持未知。真实模型与浏览器、集群现场仍由升级验收验证，S3-04F / 1.5 不关闭。

### 最终验证与提交交接

- 最终生产代码的 go test ./...、go vet ./...、go build 通过。测试夹具寿命调整后，相关 SQLite 并发和读取回归通过。
- 隔离 MySQL 的 ExecutionRecovery、CanonicalExecutionClaim、RuntimeChatCheckpoint 通过，合计 115.026 秒。未知核对只执行一次的反例在 SQLite 和 MySQL 共用。
- 隔离 MySQL 的多会话 Runtime.Run 验证通过，短会话在长会话释放前完成持久化正文及终态。PodExecPersonalApproval 用例通过。
- 同组 ReadProposalMySQL 曾在 337.95 秒失败，未按预期挂起，不能省略此记录。测试 Worker 固定两分钟寿命无法覆盖慢速数据库下的完整场景，改为跟随测试 context，保留整体测试超时和生产租约、生产工具超时。单独复测 ReadProposalMySQL 120.20 秒通过。失败时增加仅名称、状态和错误码的诊断。
- race 未运行成功，当前环境 CGO 关闭且未找到 C 编译器。真实模型、浏览器和线上升级验收未执行。旧 kubectl 首次未确认的具体故障缺少原始安全阶段记录，尚不能追溯定因。此次修复未知状态与重复核对行为，新增阶段码支持升级后定位。
- 本轮按用户要求提交当前修复，不扩展新功能。S3-04F / V5 1.5 等待线上验收，不标记关闭。
