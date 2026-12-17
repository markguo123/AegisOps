# 借鉴来源登记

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
