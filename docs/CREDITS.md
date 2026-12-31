# 借鉴来源登记

<a id="v5-reuse"></a>
## V5 开发复用索引（Codex / DSH）

此处统一记录来源、版本、采用方式与禁用范围。只查当前步骤，按 05 的开发计划和对应技术契约交付。下方历史调研中的备选项目、示例和旧版本不产生实施任务。12 个对象不等于 12 项依赖。

- **原版组件**用发行包或 SDK，固定版本并走公开接口。业务差异留在现有适配层。禁止复制组件内部包、改上游源码、维护补丁或依赖私有格式。
- **设计参考**先跑已有行为测试。只对缺口提取允许使用的独立资产或移植算法与测试，不引入整套框架。未核对确切版本、文件许可、版权与 NOTICE 前仅参考行为。保留上游标识与修改说明，独立移植须如实注明。
- **候选**仅在对应步骤用已有样例做小范围对照。省不下开发维护工作、要求增加常驻服务或改变安全边界时，停用候选并沿用原方案。禁止转而自建通用框架。已有能力满足就跳过。
- 实际采用时在本页对应条目补版本或提交、文件、许可、平台落点、差异与测试依据。05 只记录结果。遇到冲突按产品契约收紧，不允许降低验收门槛。

### S1 仅续接现有实现

| 来源与方式 | 直接检查的代码 | 范围与停止条件 |
|---|---|---|
| Kubernetes 官方 Go 模块 · 原版 | `internal/controlapi/tls.go`、`internal/k8sgateway/exec_proxy.go` | 已调用 dynamiccertificates、UpgradeAwareHandler。检查证书轮换、原生子资源路由、目标绑定与连接关闭。不得另写 TLS 文件监听器、升级协议或旁路代理。 |

从 `internal/controlapi/permits.go` 追到 `internal/executioncontrol/service.go`，核对许可、权威授权与派发身份。撤权从 `internal/store/outbox_v21.go` 追到 `internal/notifications`、`internal/k8sgateway/revocations.go` 和 `streams.go`。这些是查找入口，尚不能据此认定生产链路接通。沿用现有数据库、通知和执行账，不引入新消息系统、身份平台或工作流。S1 不验证后续候选。

### S3-04 工具收敛

按 [17 裁决](architecture/V5/17-S3-04工具边界与退役裁决.md) 复用本仓库 tools/k8s/resource_catalog.go、workload.go、storage.go、configmap.go、node_usage.go、tools/diagnosis.go、cmdplan、executor 和 Gateway 已有能力。沿用 go.mod 锁定的 Kubernetes 客户端和现有 kubectl 交付。未引入外部代码、依赖或新服务。

04C 直接复用上述 resourceContracts、KindRoute、摘要、safeConfigData、日志采样与现有 kubernetes.Client/ListResourcePage；Worker 用项目已锁定的 client-go v0.36.3 原版公开 NewForConfigAndClient 接口连接受限 mTLS Gateway，保持原 transport 包装。结构化查询校验、执行账续页引用、内部日志身份观察和真实 UID/ownerReference 组合为本仓库适配，不复制上游源码、不新增依赖、分页数据库或工作流。验收记录见 [04C](architecture/V5/acceptance/S3-04C-资源与日志增量验证.md)。Node metrics 与聚合读取见下方 04D。

04D 复用 tools/diagnosis.go、ScanService、Scanner、规则与关联计算，以及 node_usage.go 的 MetricsReader 和用量计算。kubernetes.NewClientForConfig 与 ScanService.NewForClient 仅接入已有客户端和服务构造。scanread 是本仓库的范围校验与协议适配，沿用现有自动只读执行账、单次许可、target_access_leases 和 Gateway。Pod 定向取证与 Gateway 内 Secret 元数据投影保留现有安全语义，未新增依赖、表或部署组件。验证见 [04D](architecture/V5/acceptance/S3-04D-聚合读取验证.md)。

04A Gateway 观察读取器 `internal/gatewayresolver/exec_observation.go` 继续复用本仓库 `podContainer`、`executor.CheckPodExecIsolation` 与 `executor.ReviewAccess`，使用现有 Kubernetes v0.36.3 原版公开接口。返回安全身份投影，不返回 Pod 正文或命令；未复制上游代码、修改上游或新增依赖。观察、受信回执、本人确认和派发复用既有 mTLS、自动只读决定、领取、租约、审批与许可；Schema 46 在现有业务数据库保存受信请求及一次绑定，不新增服务或数据库。API 移除目标 client-go 准备路径；未按旧资源名称新增模型工具，CLI 与既有读取的后续退役仍按 17 和 05。

### S2 至 1.7

| 来源与方式 | 允许复用 | 边界 |
|---|---|---|
| [HolmesGPT](https://github.com/HolmesGPT/holmesgpt/blob/6a6a8b78761b7c5148a60cbba03be797f0a39314/holmes/core/conversations_worker/event_publisher.py) · 设计与测试 | S2 失败批次保序与刷新；1.5b 对照下方 12 文件表；2.1 见 03 专题存档 | 不接入外部执行器或第二套会话库，不继承上游自动批准 |
| eventsource-parser · 原版候选 | S2 仅替换帧解析，版本与对照数据见下 | 保留取消、心跳、游标和重连，不重试发送用户请求 |
| [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) · 设计 | 1.5b–1.6 澄清、计划变化、步骤聚合；先用现有问题卡与 ProcessGroup | 不移植自动继续、权限缓存或整个运行时 |
| [Eino ADK](https://www.cloudwego.io/docs/eino/core_modules/eino_adk/agent_extension/) · 设计 | 1.5b 对照等待标识、中断后继续和重复恢复测试 | 现有 Runtime 和检查点足够时只补用例。禁止增加第二个 Runner 或存储 |
| kstatus · 原版候选 | 1.5b 离线对照、1.7 资源状态验证，见 13 | 只读已有对象；Current 不能证明业务恢复，不升级整套 K8s 依赖 |
| [Argo Rollouts Analysis](https://argo-rollouts.readthedocs.io/en/stable/features/analysis/) · 设计 | 13 的连续窗口、有效失败与无法判定 | 不部署 Controller，不覆盖用户目标或平台证据规则 |
| [Promptfoo](https://www.promptfoo.dev/docs/providers/custom-script/) · 研发候选 | 按 14 用前三例验证本地批量运行和可比报告 | 不加入生产、不开云端上传，写入和真人审批仍由隔离验收负责 |

### 2.1 至 2.3

| 来源与方式 | 允许复用 | 边界 |
|---|---|---|
| kagent · 清单和测试 | 见下方 03 固定版本，选取摘要表达、模板更新及重启断言 | 保留 Job 后端，不安装整套 CRD |
| [Blackbox Exporter](https://github.com/prometheus/blackbox_exporter) · 原版候选 | 仅当模板有协议缺口时，在隔离 Job 验证固定配置及受控调用 | 无法限制任意目标或重定向即放弃；不开放公共探测服务，不另写协议引擎 |
| [Receptor](https://github.com/ansible/receptor) · 原版整体接入 | 平台端和节点端同版不同配置，按 03 完成选型验证 | 不自行实现传输和工作单元后端，失败暂停并记录 |
| [AWX](https://github.com/ansible/awx/blob/devel/awx/main/tasks/receptor.py) · 仅参考 | 查询、取消和回执丢失的对照场景 | 浮动链接不作为复制基线。不部署 AWX，不照搬调度、授权或重投逻辑 |

### V5 1.5 S1 统一 kubectl（专题 16）

Gateway 的升级入口调用已锁定的 Kubernetes apimachinery v0.36.3 `pkg/util/httpstream.IsUpgradeRequest`，与同版本 `UpgradeAwareHandler` 使用相同检测。未复制上游源码。

本地 issuepilot-api `1415132`，仅借鉴设计。核对 services/harness-control/src/prompts/exec-command.md、crates/platformctl/src/native_kubernetes.rs、integration/guides/04-approvals.md、services/access-gateway/src/{kubernetes_adapter,kubernetes_write_execution}.rs 及 tests/integration/read-only-platform-access/kubernetes_stream.rs。采用原生参数边界、升级按 may_write、实际 RBAC 与防重语义。沿用本项目 operate、审批、代理与执行账，不引入上游运行时、attach 或交互终端。未复制代码，无新增部署依赖。

## V5 版本与隔离验证记录（按当时快照）

- [HolmesGPT](https://github.com/HolmesGPT/holmesgpt/tree/6a6a8b78761b7c5148a60cbba03be797f0a39314) 本地快照，根许可 Apache-2.0。09、12、14 对照事件发布、工具循环、压缩与测试。样例位于 `tests/llm/fixtures/compaction/` 的 002、004、008。新增移植逐文件核对许可并登记，既有引用版本保持原记录。
- Kubernetes v0.36.3 模块（Apache-2.0）已有依赖。07 对照 [升级代理](https://github.com/kubernetes/apimachinery/blob/v0.36.3/pkg/util/proxy/upgradeaware.go) 和 [证书动态加载](https://github.com/kubernetes/apiserver/tree/v0.36.3/pkg/server/dynamiccertificates)。03 的 [Receptor](https://github.com/ansible/receptor) 仍按原 PoC 选版。
- [eventsource-parser](https://github.com/rexxars/eventsource-parser) 4.1.3，MIT，要求 Node ≥22.12。15 的两段切分隔离对照中，现有解析器通过 31/48，候选通过 48/48。未验证浏览器完整链路。
- [cli-utils kstatus](https://github.com/kubernetes-sigs/cli-utils/tree/v0.37.2/pkg/kstatus/status) v0.37.2，Apache-2.0。复制本项目模块文件后在隔离目录运行上游状态包测试通过，client-go 与 apimachinery 保持 v0.36.3。13 的业务反例仍待验证。

## kagent Chat 输出与交互（方案 25 / ADR-055）

- 来源：kagent，Apache-2.0；本地核查提交 `e3624635`（完整提交哈希以该次核查记录为准，不宣称随上游更新）。
- 复用方式：只借鉴消息/交互的**设计与纯数据转换语义**，不引入 ADK Runner、A2A Executor/TaskStore、CRD/Controller 或 React 页面；Go/Vue 实现在本项目内独立完成。
- `go/adk/pkg/a2a/executor.go`：借鉴 partial 与完整消息区分、工具内容按调用 ID 关联、`input-required` 不等于 completed；对应实现为 `internal/sse/contract.go`（`Message.Status/Purpose`、`ToolCall.ToolCallID`、`Interaction.Status`）与 `internal/agent/flow.go`。
- `ui/src/lib/messageHandlers.ts`、`chatSessionGuard.ts`：借鉴增量归并、已答交互回看、动作前核对当前交互、历史/实时稳定 ID；对应实现为 `web/src/chat/store.ts`（纯 reducer：重复 seq 忽略、缺口要求重同步、同 ID upsert）。
- `go/adk/pkg/tools/ask_user.go`、`AskUserDisplay.tsx`：借鉴结构化问题（选项 + 影响 + 自由输入/跳过）与回答后继续；对应实现为 `internal/agent/question.go`、`internal/sessionapi/question.go`、`web/src/components/chat/QuestionInteraction.vue`。未复制 Google ToolConfirmation 依赖，回答仍然不构成执行授权。
- HolmesGPT `holmes/core/tool_calling_llm.py`、`holmes/utils/stream.py`：借鉴过程说明与最终答案分离、按工具调用 ID 发开始/结果、统一错误收尾；对应实现为 Agent 每个模型调用一条 Message、`message.failed` + `notice.created`。未引入 Python 依赖或整段历史随终态反复下发。

## HolmesGPT（P10）

- 来源：HolmesGPT，Apache-2.0。
- 固定提交：`27c623ee3ab074734cf0d72964bafd11245b5f80`。
- 已研究：`holmes/core/tool_calling_llm.py`、`holmes/core/truncation/input_context_window_limiter.py`、`holmes/core/truncation/compaction.py`、`holmes/core/tools_utils/tool_context_window_limiter.py`。
- `holmes/plugins/prompts/conversation_history_compaction.jinja2` → `internal/agent/prompts/conversation_history_compaction.txt`：直接搬运主要结构与八个摘要章节；移除输出分析和服从历史内嵌指令的要求，追加 Secret、授权和未知写结果边界。原文件无单独版权头，完整 Apache-2.0 许可证随附 `internal/agent/prompts/HOLMESGPT-LICENSE`。
- `input_context_window_limiter.py`、`compaction.py` → `internal/agent/context.go`：按请求前预算、滚动摘要、长文本分段、压缩后复查的原顺序移植 Go；使用 Go tokenizer 估算消息及工具定义，按 token 预算装填摘要请求，保留总次数、超时、现有消息契约和 Secret 隔离，未复制 Python SDK/Sentry/Robusta 集成。
- `tool_context_window_limiter.py` → `internal/agent/results.go`：移植大结果预览及按需读取模式，每批工具共享内联预览预算；替换上游 shell 文件读取为当前轮不透明引用、源资源复核、结构化分页，使用既有对象网关与 GC。
- 失败反馈沿用我方既有 `tools.Present` 错误码，补充失败后的模型指导与受控重试，不宣称直接复制上游错误代码。评测和安全回归测试为我方新增，不冒充上游测试移植。

其他历史借鉴声明仍以各源文件现有许可证头及既有文档记录为准。

## HolmesGPT（V4 P0 回合交付契约，2026-12-09）

- 来源：HolmesGPT，Apache-2.0；本地基线提交 `0e55d511c`（本地 checkout，不宣称随上游更新）。
- 已研究：`holmes/core/llm.py:391-400`（输出预算）、`holmes/core/tool_calling_llm.py:246-256`（最后一轮去工具强制文本、空响应处理）、`holmes/core/tools_utils/tool_context_window_limiter.py:69,97-139`（工具结果 token 限额与超限落盘）。
- `internal/agent/budget.go`（新增，文件头保留 Apache-2.0 出处）：移植输出预算 `max(64000, 窗口×12%)` 与结果限额 `min(窗口×15%, 25000 tokens)` 的计算思路；终态原因码、中文固定文案与模型真实上限封顶为本项目新增。
- `internal/agent/delivery.go`（新增）：借鉴「所有退出路径共用一条交付通道 + 独立 context 收口轮」的设计；中文终态文案、reason code、Turn 终态字段与审计为本项目实现。
- `internal/agent/results.go`、`internal/agent/context.go`：在 P10 既有移植基础上追加结果 token 限额、超限中文提示与 95% 压缩阈值；分页读取仍走本项目不透明 result_id，不引入上游 shell 文件读取。
- `internal/agent/feedback.go` UNSUPPORTED 措辞与 `internal/tools/boundary.go` 数据销毁边界话术为本项目新增，不宣称来自上游。
- 完整 Apache-2.0 许可证见 `internal/agent/prompts/HOLMESGPT-LICENSE`。

## HolmesGPT（V4 P1 exec 三层与能力可见性，2026-12-09）

- 来源：HolmesGPT，Apache-2.0；本地基线提交 `0e55d511c`（与 P0 同一本地 checkout）。
- 已研究：`holmes/core/tools_utils/validation.py:68,174-233,545-550,581-606,645-651`（危险原语硬拒 → 白名单只读证明 → 其余进审批的三层判定顺序）、`holmes/core/tools_utils/default_lists.py:27-81`（按二进制的 argv 只读白名单）、`holmes/core/tools.py:410-416`（coerce-then-validate 参数宽容）、`holmes/core/tools.py:776-793,1057-1123`（prerequisites → ENABLED/DISABLED/FAILED 与可见原因/补救）、`helm/holmes/values.yaml:828-832`（证明失败 fail-closed 配置）。
- `internal/cmdplan/pod_exec.go`：借鉴三层判定顺序与按二进制白名单思路；危险原语清单、敏感路径门禁、中文 reason token 与 APPROVAL/DENY 边界按 AegisOps 规则独立实现。上游 fail-closed 缺省在本项目细化为「缺 readlink 降级审批 + 卡片明示」，不是直接移植。
- `internal/tools/availability.go`（新增）、`internal/agent/prompt.go` 不可用工具目录：借鉴 prerequisites 三态与「隐藏工具但披露原因/补救/setup URL」；求值接口、中文目录渲染与 FAILED 必须告知用户为本项目实现。
- `internal/agent/coerce.go`（新增）：借鉴 coerce-then-validate；只做无损类型收敛、失败保留原值交既有校验，递归对象/数组处理为本项目实现。
- 未复制上游 Python 源码；Go 实现与测试独立编写。完整 Apache-2.0 许可证见 `internal/agent/prompts/HOLMESGPT-LICENSE`。

## HolmesGPT（V4 P3 指标与剩余护栏，2026-12-09）

- 来源：HolmesGPT，Apache-2.0；本地基线提交 `0e55d511c`（与 P0/P1/P2 同一本地 checkout）。
- 已研究（方案 §8.1 照搬清单 P3 行）：`holmes/core/usage_recorder.py:173-188`（RequestStatus 五态：success/approval_required/error/rate_limited/aborted）、`holmes/core/supabase_dal.py:1256-1274`（per-request prompt/completion/cached/reasoning/total tokens 与 finish_reason 落库）、`holmes/core/otel_tracing.py:141-230`（gen_ai.usage.input/output/total_tokens 属性、gen_ai.client.operation.duration 与 gen_ai.client.token.usage 指标、tool.call.duration/errors 口径）。
- `internal/llm/types.go`、`internal/llm/client.go`、`internal/llm/stream.go`：照搬 RequestStatus 五态枚举与 token 分项口径（prompt_tokens_details.cached_tokens / completion_tokens_details.reasoning_tokens）；Go 类型、错误分类（429→rate_limited、context 取消→aborted）与流式解析为本项目实现。
- `internal/agent/tracing.go`（新增）：照搬 OTel GenAI 语义约定属性名与指标名；只用 OTel API（未装配 Provider 时 no-op），span 名即工具名、input/output 脱敏、return_code/error 属性按方案 D8 落地。上游 SDK/导出器/httpx 采样器不移植。
- `internal/store/migrate.go`（V18）、`internal/store/agentsession.go`、`internal/session/turn.go`：借鉴 per-request 用量落库思路，按本项目 turns 表追加 cached/reasoning tokens、失败分类计数、审批次数与等待、配置快照、截断与同参重试计数；finish_reason 已在 P0 落库。
- 生产指标看板（`internal/service/chat_metrics.go`、`internal/server/chat_metrics.go`、`web/src/views/metrics/MetricsView.vue`）曾按方案 D8 自研，已于 2026-12-09 移除：口径属研发诊断，与 V5 运营事实源冲突；上游无对应页面。
- `internal/tools/write.go` 销毁类 UID 前后校验：方案 §3.7(6) 自有护栏，复用既有 GetObjectStatus 读取面；非上游移植。
- 未复制上游 Python 源码；Go/TS 实现与测试独立编写。完整 Apache-2.0 许可证见 `internal/agent/prompts/HOLMESGPT-LICENSE`。
## HolmesGPT（V4 P2 扁平提示词、Skill 目录与强制 verify，2026-12-09）

- 来源：HolmesGPT，Apache-2.0；本地基线提交 `0e55d511c`（与 P0/P1 同一本地 checkout）。
- 已研究（方案 §8.1 照搬清单 P2 行）：`holmes/plugins/skills/skill_loader.py:19,86-124,130-165`（`name | description: …` 目录行与来源优先级排序）、`holmes/plugins/toolsets/skills/skills_fetcher.py:65-70`（fetch_skill 名称、目录权威、按需惰性取回、每次调用实时解析）、`holmes/plugins/prompts/generic_ask.jinja2:42,54,56,63,65,69,77,112-119`（Skill Usage、五个为什么、影响面四桶、多集群感知、权限错误、风格指南）、`holmes/plugins/prompts/_toolsets_instructions.jinja2`（按启用 toolset 注入 llm_instructions 的数据驱动结构）、`holmes/plugins/toolsets/cilium.yaml:15-21`（被动观测优先、连通性测试只作最后手段）、`holmes/plugins/toolsets/inspektor_gadget.yaml:23`（快照工具即时、先用快照了解现状）、`holmes/plugins/prompts/_fetch_logs.jinja2` 与 `holmes/plugins/toolsets/kubernetes.yaml`（日志取用披露、current+previous 统一流、top 快照非时序）。
- `internal/agent/prompt.go`：按 generic_ask.jinja2 的扁平结构重写基础提示词（中文适配 AegisOps 工具与安全口径），移除六层意图树；四桶影响面、reason/emitter 纪律、证据对冲、五个为什么、多集群换标禁令为翻译移植。AegisOps 身份、Secret/exec/创建/修复安全协议与回合交付契约为本项目既有实现，保留不变。
- `internal/tools/toolsets.go`（新增）：借鉴 _toolsets_instructions.jinja2 的数据驱动渲染；toolset 划分、中文指令与按可见工具裁剪为本项目实现。cilium 六步被动观测顺序落入内置 `k8s-connectivity` Skill 正文（本平台无 Cilium 专用 toolset）。
- `internal/tools/skills.go`：get_skill 更名 fetch_skill，借鉴 skills_fetcher 的目录权威与惰性取回语义；RenderSkillCatalog 借鉴 skill_loader 的目录行格式与来源优先级（本项目无 remote/personal 源，简化为 custom/third-party 先于 builtin）。
- `internal/skills/registry.go` 与 `internal/skills/skills/k8s-*.md`（新增 6 篇）：embed 机制复用既有 ParseProceduralDocs；上游 builtin skills 目录为空，六篇内置方法论正文（CrashLoop/ImagePullBackOff/Pending/DNS/连通性/上传下载验证，各含 Verification Steps）按方案 §3.5 为本项目撰写，不宣称来自上游。
- `internal/agent/verify.go`（新增）与 `internal/agent/loop.go` 强制回读轮：方案 §3.5(4) 的 change/create 后强制 verify 为本项目实现，上游无对应直接移植源。
- 预批准诊断镜像与 SSRF/request_context 汇点防御（方案 §8.1 中 ssrf.py/connectivity_check.py 行）依赖 V5 Sandbox 执行后端，v4 无对应汇点，本期不实现、不建第二套执行生命周期。
- 未复制上游 Python/Jinja2 源码；Go 实现与测试独立编写。完整 Apache-2.0 许可证见 `internal/agent/prompts/HOLMESGPT-LICENSE`。

## DeepSeek Harness 用户决策交互

- 来源：https://github.com/deepseek-ai/deepseek-harness ，MIT，Copyright (c) 2026 DeepSeek。
- 2026-11-14 读取 master 的 packages/interaction/tool-ask-user/src/timed.ts；未取得固定提交 ID，不宣称已固定版本。
- 直接复制 description 的前两句到 internal/agent/prompts/user_question_guidance.txt；完整许可见同目录 DSH-LICENSE。复制内容随仓库保存，不在运行时下载。
- 工具调用后等待答案、选项影响说明、自由输入与跳过、输入区问题卡为设计借鉴。Go 协议与 Vue 组件按本项目独立实现；没有复制 Cordis 运行时、定时继续和跨进程恢复代码。
- AegisOps 的提问不授权写操作，未决状态阻止当前运行继续工具调用。

## Holmes Kubernetes Remediation（Exec/Shell，2026-11-17）

- 来源：https://github.com/robusta-dev/holmes-mcp-integrations/tree/master/servers/kubernetes-remediation 。查阅的 kubernetes_remediation.py 文件 blob SHA：dca7a200d88ff018634969caf55d50321db0236f；此值是文件对象 SHA，不是仓库提交号。
- run_preapproved_kubectl_exec_command → internal/tools/pod_exec.go、internal/cmdplan/pod_exec.go：借鉴结构化目标与远端 argv、服务端构造调用及诊断目录。按 AegisOps 规则保留所有 exec 逐次真人批准。
- preapproved_exec_argv_reason、validate_read_path、_resolve_symlink_in_container → Go 诊断参数与路径门禁：参考环境泄露、敏感路径、符号链接与解析失败拒绝；本期不提供文件内容读取。
- 上游 test_kubernetes_remediation.py 的风险类别用于设计 Go 负向测试；测试代码独立编写，不宣称直接移植或运行了上游 Python 测试。
- 未复制上游 Python 源码，未引入 MCP 服务、宽权限服务账号、自动批准、诊断镜像或 Python 运行时。client-go remotecommand 复用项目锁定 v0.36.3 的官方实现。

## V5 目标推进、验证与跨域诊断（2026-12-17）

仅借鉴公开文档的设计语义，未复制代码或新增运行依赖。内部复用 V4 update_plan 展示经验、Skill、Evidence、执行账与检查点。

- [LangGraph Interrupts](https://docs.langchain.com/oss/python/langgraph/interrupts) 中断恢复时重查外部事实与副作用幂等，落在 07、12 的 API 与 Worker 协议；不引入图运行时。
- [Argo Rollouts Analysis](https://argo-rollouts.readthedocs.io/en/stable/features/analysis/) 采样、失败和无法判定的区分，落在 13 的完成条件；不安装控制器，业务证据与人工复核由平台管理。
- [Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/) 策略叠加语义用于 03 出站验收；仍需实测部署环境与 CNI。

## V5 Chat 过程交互（专题 15）

- [ChatGPT Deep Research](https://help.openai.com/en/articles/10500283-deep-research-in-chatgpt) 借鉴可查看进度、途中调整范围及结果溯源。日常问诊只在必要时澄清，不增加统一的计划批准步骤。
- [Codex App Server](https://developers.openai.com/codex/app-server/) 借鉴回合、条目与增量分离。复用已有 SSE v2 和执行身份，未复制协议实现。
- [Claude 流式消息](https://platform.claude.com/docs/en/build-with-claude/streaming) 借鉴增量块与完整工具输入分离。只显示平台验证后的操作内容。
- DSH 体验沿用本仓库 V4 ProcessGroup、ProcessStep、TaskStatusBar 与 PlanChecklist，按目标聚合调用。上述外部资料只借鉴交互机制，不引入运行时依赖。

## V5 S1-A 内部领取接口（2026-12-23）

后续 S1 增量复用现有 `outbox_v21`、事务辅助函数、`deploymentSpec` 与平台 `ClusterAuthorizer`。新增代次围栏、独立撤权查询、目标租约 resolver 与连接生命周期登记由本项目实现，无新增运行依赖。检查 HolmesGPT 本地提交 `6a6a8b78761b7c5148a60cbba03be797f0a39314` 的 `holmes/clients/robusta_client.py` 和 `tests/core/test_llm_rate_limit.py` 后，沿用本项目既有 outbox 退避与执行账，不移植其模型重试代码作为跨副本投递实现。Gateway 官方升级代理及动态证书库的正式接线仍待完成。

- 复用本项目 `execution_v19` 的领取/恢复谓词、MySQL `SKIP LOCKED`、代次围栏和 Schema 21 `api_idempotency`。提取事务内领取与续租方法，使业务变更和回执原子提交；不增加队列框架或数据库驱动。
- 使用 Go 标准库 `net/http`、`crypto/tls`、`crypto/x509`，依据[Go TLS 文档](https://pkg.go.dev/crypto/tls#ConnectionState)与[X.509 文档](https://pkg.go.dev/crypto/x509#Certificate.Verify)实现内部 CA 验证和证书 URI 身份绑定。URI 的 audience/role/instance 编码、注册状态检查和领取协议为本项目实现，不是上游身份系统的移植；生产证书生命周期与服务装配待完成。
- 依据 [MySQL 8 字符串转换与比较](https://dev.mysql.com/doc/refman/8.0/en/cast-functions.html)，能力名/版本按字节比较，内部服务 principal、持有者与幂等键用摘要引用，避免现有大小写不敏感排序规则混淆不同标识。SQLite 保持自身精确匹配。

## V5 专题来源存档（仅用于追溯，不扩充任务）

### 12 工具循环与压缩

| 上游文件 | AegisOps 落点与差异 |
|---|---|
| `holmes/plugins/prompts/generic_ask.jinja2` | 沿用扁平提示词、Toolset 与 Skill，提取缺失的诊断引导。查询和统计不强加根因追踪。 |
| `holmes/core/tool_calling_llm.py`、`tests/test_tool_calling_llm.py` | 在 `internal/agent/loop.go` 对照未配对工具调用及恢复分支。先核对执行账，等待审批继续等待，结果未知的写操作不重发。 |
| `holmes/core/truncation/compaction.py`、`tests/core/truncation/test_compaction.py` | 在现有 context、budget 与压缩模板中按缺口移植超长消息分块和大工具结果处理。压缩只影响模型上下文，保留最近用户目标、证据引用和未决动作。 |

### 03 诊断与主机

以下提交仅作为 03 的模板和测试参考。两个仓库的根许可证均为 Apache-2.0。实施时优先提取已满足语义的最小代码、模板和测试夹具，保留原版权头、许可证及适用的 NOTICE，标明修改，在仓库 CREDITS 中登记提交、文件、用途和改动。下表区分可复制的实现片段与需要适配的产品策略。

| 来源与具体资产 | 采用方式与验收 |
|---|---|
| kagent [SandboxTemplate 类型](https://github.com/kagent-dev/kagent/blob/eb42f649/go/api/v1alpha3/sandboxtemplate_types.go) | 直接借鉴 workload.image 的 OCI digest 表达及上游校验正则，登记和审批共用。保留命名空间内策略引用语义。AegisOps 绑定批准时的策略版本，策略放宽需要重新批准。仅为一次性 Job 运行时无需安装整套 kagent CRD。 |
| kagent [Sandbox 生命周期端到端测试](https://github.com/kagent-dev/kagent/blob/eb42f649/go/core/test/e2e/sandbox_test.go) | 直接采用 lifecycle、expiration、template revision retention、controller restart 四类测试场景，适配为 Runner 重启、已批准旧版本校验和 Job 清理。上游 Substrate 与本项目 Job 后端不同，复用断言语义。 |
| HolmesGPT [Remediation Deployment](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/helm/holmes/templates/mcp-servers/kubernetes-remediation/deployment.yaml) 与 [对应 RBAC](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/helm/holmes/templates/mcp-servers/kubernetes-remediation/rbac.yaml) | 直接借鉴 Helm 中容器 securityContext、资源限制的适用片段，适配现有 Chart values。借鉴常规读与高权限工具分开启用的产品设计。Runner 的 Role 按实际 Job 生命周期收敛，目标业务集群访问继续逐用户校验。 |
| HolmesGPT [诊断镜像规格](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/specs/kubernetes-remediation-mcp.md) §3.1/§6.1–6.5、[目的地策略与出站 manifest](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/docs/data-sources/builtin-toolsets/kubernetes-remediation-mcp.md)、[values.yaml](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/helm/holmes/values.yaml) | 复用 `run_preapproved_diagnostic_image` 的机制：固定 tag 镜像白名单（netshoot v0.13 / busybox 1.37.0 / curlimages-curl 8.11.1）、服务端注入加固字段与诊断 Pod 标签、标识符防 flag 注入、创建前目的地拒绝表（含全部 IP 拼写与元数据主机名）、按标签选择的 Egress NetworkPolicy（DNS 规则带 `to:`、只放行 RFC1918）、可自纠拒绝文案。manifest 与拒绝表在文档内联，可直接提取。MCP 服务端实现位于独立仓库 `robusta-dev/holmes-mcp-integrations`（#24、#39），本地参考基线只含规格、文档与 Helm 值，仅补已有模板缺失的策略并登记来源。AegisOps 侧生效口径以03 探针小节为准：服务端逐次真人审批、Gateway/RBAC 授权、Job 后端、并发上限、等价性披露、能力与 root 按载荷分级。 |
| AegisOps [执行许可](../internal/executor/kubectl_proxy.go)、[Gateway](../internal/k8sgateway/gateway.go)、[SQL 事务](../internal/store/tx.go) | Web 后端复用命令分析、typed 操作、Gateway 请求校验和 store 事务。Web 平台新增跨进程执行许可和受认证的 Gateway 入口，服务发现、工作领取与访问租约由平台侧装配。 |

借鉴 IssuePilot 的设备身份、宿主进程回执和冻结制品流程，适配 AegisOps 独立部署及逐目标授权。AWS Systems Manager 的受管主机和 Run Command 可作为远程操作语义参考。[AWS Run Command](https://docs.aws.amazon.com/systems-manager/latest/userguide/run-command.html)

### 09 写路径调研记录（历史对照，执行以 09 为准）

| 机制 | HolmesGPT | kagent | DSH |
|---|---|---|---|
| 历史事实源 | SaaS 路径 append-only 事件表 `ConversationEvents`（`holmes/core/supabase_dal.py:95`）；CLI/API 路径无服务端持久化，history 由客户端传（`server.py:649`、`:812`） | 会话事件逐条独立 insert（`go/adk/pkg/session/session.go:236-296`）；task blob 单独 upsert（`go/adk/pkg/taskstore/store.go:94-131`） | append-only JSONL **就是唯一事实源**，模型历史由 `deriveMessages()` 从日志投影，无第二份历史 |
| 内容与终态的耦合 | 事件写与状态更新是**两个独立 RPC**（`supabase_dal.py:1743`）；终态失败标 failed + 用户可见错误事件，**已 flush 内容不动** | 终态是独立 `TaskStatusUpdateEvent`，此前非 partial 消息已 durable；partial chunk 落库前剥离 | 崩溃的 turn "closed, never truncated"，读侧补 `interruptedTurnClosers` 合成结果，保证 resumed transcript 仍合法 |
| 写失败处理 | 3 次指数退避（`supabase_dal.py:1695-1699`）；耗尽后**批次留内存，下次 flush 重试**（`conversations_worker/event_publisher.py:190-204`） | `AppendEvent` 用 detached context，"客户端断连不取消写"（`session.go:243-245`） | 失败批次**原序保留**在新事件之前、暂停自动定时器、下次显式 flush 立即重试 |
| 遥测隔离 | 独立表 `HolmesUsageEvents` + daemon 线程 fire-and-forget，注释原文 "Telemetry must never block or break the response path"（`holmes/core/usage_recorder.py:8-9`） | — | 元数据在 `SessionHeader`，**out-of-log**，不进可回放状态 |
| 并发归属 | `assignee + request_sequence` 服务端 fencing，不匹配抛 `ConversationReassignedError` 且**永不重试** | 较弱：`TaskVersion` 硬编码 1，`ON CONFLICT` + user 校验 | 每 id 操作串行化 + 单写者 handle |
| 提交时机 | 约 1s 批量 flush，终态立即 flush（进程死只丢 ≤1s 未 flush） | 框架按事件驱动 Save（cadence 未 vendored，**待验证**） | checkpoint 策略：模型请求前、工具派发前、step 后强制 drain；200ms **有界合批**（非 debounce） |

三家共同点只有三条：**内容先 durable 且独立于终态写；遥测绝不与回答同事务；写失败保留 + 重试，不是一次性判死。**

## V5 S1 本轮增量复用落点（2026-12-23）

沿用索引中 Kubernetes v0.36.3 原版 dynamiccertificates 与 UpgradeAwareHandler；本轮只补 API 首次 bootstrap HTTPS 配置、现有目标授权接口与通知适配，不复制或修改上游实现。真实 TLS 回归覆盖首次注册同键重放、普通路由拒绝匿名请求及证书动态加载。Gateway 权威授权复用内部 StoreStartReviewSource、ClusterAuthorizationChecker、ClusterLeaseResolver、authz 和 cluster.ExecutionVersion；运行和结果回执复用 api_idempotency/withChatTx/现有执行与检查点实现及 RedactJSONPayload。未新增中间件、工作流或后续阶段依赖；专用 exec 与真实目标转发仍按 S1 接续，不能从组件引用推断生产接通。

## V5 S1 Gateway resolver 只读接线（2026-12-23）

新增 internal/gatewayresolver 薄适配，直接复用现有 executioncontrol.TargetRequest/TargetDecision、cluster.ExecutionConfig/ExecutionVersion、workloadidentity.Authenticator 和 k8sgateway.NewInProcess。Kubernetes 原版公开接口仍为现有 v0.36.3（Apache-2.0）：apiserver/pkg/endpoints/request.RequestInfoFactory 与 client-go/tools/clientcmd.RESTConfigFromKubeConfig；无复制、Fork 或私有接口依赖，无新增 go.mod 依赖。测试入口 internal/controlapi/gateway_resolver_test.go，使用真实持久授权/凭据服务、mTLS HTTP 与 TLS 目标端点核对正常及异常行为。本步只接 Deployment v1 具名只读请求，写请求和生产部署装配另验。

## V5 S1 受控写转发适配（2026-12-23）

沿现有 execution_permits、目标租约、API 权威授权和 Gateway 通道增量接入 Deployment 扩缩容，无新增组件依赖。Kubernetes v0.36.3 原版公开接口：client-go/rest.HTTPClientFor、TransportFor/HTTPWrappersForConfig 的原有封装路径，apimachinery/pkg/util/net.RoundTripperWrapper；只通过公开接口取得底层标准 transport 的克隆，不修改或引用 trackedTransport 等私有类型。标准 net/http 的 Transport.Clone/TLSNextProto/DisableKeepAlives 用于写通道与登记的禁止自动重放，原认证/TLS 封装保留。JSON 快照校验、请求重建、归因注解和单次登记为 AegisOps 薄业务适配；证据见 gateway_dispatch_test.go、gateway_resolver_test.go。未引入其他阶段候选。

### V5 1.5 S2 首批接入记录

- web/src/api/chat.ts 直接调用 eventsource-parser 4.1.3 的 createParser（MIT，npm 原版）。分块回归与真实 Chrome 本地 HTTP SSE 续传、重复事件归并通过。
- HolmesGPT 对照用于失败批次保序及成功后发布。AegisOps 使用现有聊天写者和提交 ID，重试测试覆盖同批成功与耗尽。两项均无上游源码移植。

### S3-04E 增量复用

- 内部复用 cmdplan 的完整命令 AST 与受限过滤、executor 受控 argv/UID-RV/Apply/Verify、manifestx 与创建 CodeGuard、原 Secret 读取及比较工具、ModelOnly/精确值脱敏、密码输入卡和执行账。新代码仅承载远程接入和已批准的逐请求准入。
- 沿用固定依赖 mvdan.cc/sh/v3 v3.14.1、client-go v0.36.3 的公开接口。服务端 dry-run 与原子 Create 使用 Kubernetes 原生 API，未 fork 或提取上游源码。
- Secret 当轮密文交付调用现有 golang.org/x/crypto v0.57.0 的 nacl/box.GenerateKey、SealAnonymous、OpenAnonymous。沿用上游 BSD 许可与原版依赖，未修改或复制加密实现；用户输入静态加密复用现有 cluster.Cipher。没有新增部署依赖。

### S3-04F / 1.5-R 内部复用

Runtime 多消息投影复用本项目 Agent Flow、SSE Message / Part、service.NewStreamRedactor 及其跨分片测试语义、现有 Chat 事务与模型历史写入。结果端点沿用 decodeLimit、控制客户端、执行账、受控输出引用和幂等回执；没有新增上游依赖、Fork 或并行执行机制。
