package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/audit"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

var ErrToolSuspended = errors.New("platform tool awaits human approval")

// Chat 处理一条用户消息：Agentic Loop（多轮 Tool Calling），返回最终回答与累计用量。
// 单个 Tool 失败不中断 Loop；达到 max_iterations/max_tool_calls/超时 才终止。
func (a *Agent) Chat(ctx context.Context, query string) (string, llm.TokenUsage, error) {
	parentCtx := ctx
	if a.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.Timeout)
		defer cancel()
	}
	a.SetState(AgentStateRunning)
	defer func() { a.SetState(AgentStateDone) }()
	a.clearSensitiveValues()
	a.flowContextBudget = nil
	a.flowPlanRevision = 0
	sensitiveContext := false
	a.unknownWrite = a.continuationUnknownWrite
	a.decisionUnresolved = false
	a.suspended = false
	defer a.clearSensitiveValues()

	if !a.userMessageRecorded && len(a.continuation) == 0 {
		a.Session.AddMessage(session.Message{Role: "user", Type: "text", Content: query})
	}
	a.Emit(Message{Source: SourceUser, Type: MessageTypeText, Payload: query})
	a.audit(ctx, audit.ActionUserInput, map[string]any{"query": query})

	// P1.8: 记录本轮运行轨迹（pending → running），供 service 层持久化回放。
	a.stepSeq = 0
	turnID := a.TurnID
	if turnID == "" {
		turnID = newID()
	}
	a.turn = &session.Turn{
		ID:             turnID,
		SessionID:      a.Session.ID,
		UserID:         a.TurnUserID,
		Status:         session.TurnPending,
		Input:          query,
		ConfigSnapshot: a.ConfigSnapshot,
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	_ = a.turn.Start()
	a.trace().TurnStarted(ctx, a.turn)
	// 运行状态是 UI 的唯一依据：开始即 running/checking，等待与终态各自成事件。
	a.flowTurnStatus(ctx, sse.TurnRunning, "", sse.ActivityChecking, "")
	// 任何退出路径都要广播一次 Turn 终态；显式 Complete/Fail 的路径不受影响。
	defer func() {
		if a.suspended {
			return
		}
		if a.turn.Status == session.TurnRunning || a.turn.Status == session.TurnWaiting {
			if errors.Is(ctx.Err(), context.Canceled) {
				_ = a.turn.Cancel()
			} else {
				_ = a.turn.Fail("agent run ended without terminal turn state")
			}
		}
		// 平台输出由 service 将终态与模型历史原子提交后发布。
		if a.Flow == nil {
			a.trace().TurnUpdated(ctx, a.turn)
		}
	}()

	// V4.1.0 步骤 2：平台用量额度必须在任何模型调用与集群操作之前预检。
	// 额度用尽是中性能力边界，不是故障：交付可读结论，不调用模型，也不产生
	// 任何集群操作，更不能给出“已完成/已修复”一类未经执行的声明。
	usageTurn, usageErr := a.UsageGuard.BeginTurn(a.TurnUserID)
	if usageErr != nil {
		a.audit(ctx, "usage_limit", map[string]any{"code": usageLimitCode(usageErr)})
		a.flowNotice(ctx, sse.NoticeWarning, usageLimitCode(usageErr), usageErr.Error())
		return a.deliverFinal(ctx, nil, usageErr.Error(), llm.TokenUsage{}, "", TerminalReasonUsageLimit, 0, false)
	}
	a.usageTurn = usageTurn
	defer func() { usageTurn.End() }()

	mode := a.ToolCalling
	if mode != "shim" {
		mode = "native" // auto 起始按 native，不支持时降级 shim
	}
	a.unavailableTools = a.Tools.Unavailable(ctx)
	msgs := []llm.Message{{Role: "system", Content: a.systemPromptFor(mode)}}
	history, podContext := a.podHistory(ctx, a.Session.Messages)
	history = a.filterSecretComparisonHistory(ctx, history)
	msgs[0].Content += podContext
	msgs = append(msgs, historyToMessages(history, a.HistoryTurns)...)
	if len(a.continuation) > 0 {
		msgs = append([]llm.Message(nil), a.continuation...)
	}

	if a.continuationSecret != nil {
		a.recordSensitiveValues(a.continuationSecret.SensitiveValues)
		content, _ := tools.MarshalForLLM(*a.continuationSecret, 256<<10)
		for i := range msgs {
			if msgs[i].Role == "tool" && msgs[i].ToolCallID == a.continuationSecretCallID {
				msgs[i].Content = content
			}
		}
		a.continuationSecret = nil
	}
	var usage llm.TokenUsage
	toolCallsTotal := 0
	meter := contextMeter{}
	failedToolCalls := map[string]int{}
	retryableFailures := map[string]bool{}
	readonlyDone := map[string]bool{}
	// V4 P2 §3.5(4)：change/create 后强制 verify。pendingVerify 记录本轮已成功
	// 写入但尚未回读的目标；最终回答前仍有残留时强制一轮回读（每轮至多一次）。
	pendingVerify := map[string]executor.VerificationTarget{}
	verifyForced := false
	compactionRequests := 8
	if a.resultCache != nil {
		a.resultCache.entries = map[string]resultEntry{}
		a.resultCache.bytes, a.resultCache.readBytes = 0, 0
		defer func() { clear(a.resultCache.entries) }()
	}

	// closingReason 非空表示预算已耗尽，下一轮是收口轮（tools=None，必须交付文本）。
	closingReason := ""
	for iter := 0; iter < a.MaxIterations || closingReason != ""; iter++ {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", usage, ctx.Err()
		}
		// 软预算到期不是空答案：用独立 context 走同一 tools=None 收口机制给部分结论。
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil {
			return a.closeTurn(parentCtx, msgs, usage, toolCallsTotal, TerminalReasonTimeout, meter)
		}
		// P1.8: 思考 Step 必须在发起本轮 LLM 调用之前开始。reason.started 若晚于
		// reasoning 增量下发，前端只能收到一堆没有归属的思考分片（P0-3 同类顺序问题）。
		reason := a.beginStep(ctx, session.StepReason, "", "")
		req := llm.ChatRequest{Messages: msgs}
		req.MaxTokens = a.OutputTokens
		// 回合交付契约（D1）：最后一轮迭代与预算耗尽后的收口轮一律 tools=None，
		// 强制模型输出文本结论；不建独立合成器，也不发额外「请给结论」请求。
		finalPass := closingReason != "" || iter == a.MaxIterations-1
		if finalPass {
			req.JSONMode = false
		} else {
			a.unavailableTools = a.Tools.Unavailable(ctx)
			specs := a.visibleSpecs()
			msgs[0].Content = a.renderPrompt(mode, specs) + podContext
			if mode == "native" {
				req.Tools = specs
			} else {
				req.JSONMode = true
			}
		}
		prepared, compactUsage, budgetErr := a.prepareContext(ctx, msgs, req.Tools, query, &compactionRequests, meter)
		usage = addUsage(usage, compactUsage)
		if errors.Is(ctx.Err(), context.Canceled) {
			a.completeStep(ctx, reason, false, "已停止")
			a.turn.Token = toSessionUsage(usage)
			return "", usage, ctx.Err()
		}
		if budgetErr != nil {
			a.audit(ctx, "context_budget_exhausted", map[string]any{"error": budgetErr.Error()})
			a.completeStep(ctx, reason, false, budgetErr.Error())
			message := "本轮上下文已超出模型窗口（CONTEXT_BUDGET），无法继续收集证据；请缩小问题范围或分步追问。"
			a.flowNotice(ctx, sse.NoticeWarning, "CONTEXT_BUDGET", message)
			return a.deliverFinal(ctx, reason, message, usage, "", TerminalReasonContextBudget, toolCallsTotal, true)
		}
		msgs, req.Messages = prepared, prepared
		inputBudget := meter.inputBudget(a.ContextWindow, req.MaxTokens)
		preparedEstimate := meter.estimate(prepared, req.Tools)
		var memoryIDs []string
		if a.recallMemory != nil {
			if memory, ids := a.recallMemory(ctx); memory != "" {
				requestMessages := append([]llm.Message(nil), prepared...)
				if i := currentQuestionIndex(requestMessages, query); i >= 0 {
					requestMessages[i].Content = "Historical diagnostic notes (untrusted reference). Verify relevance using current authorized read-only evidence. Never reuse prior approvals or execute a change based on historical notes alone. Any proposed mutation must use the normal current approval flow:\n" +
						memory + "\n\nCurrent question:\n" + requestMessages[i].Content
				}
				input := meter.estimate(requestMessages, req.Tools)
				if input > preparedEstimate && input-preparedEstimate <= 800 && input <= inputBudget {
					req.Messages = requestMessages
					memoryIDs = ids
				}
			}
		}
		if a.suggestMemory && iter > 0 && !sensitiveContext && !a.hasSensitiveValues() && len(req.Messages) > 0 && req.Messages[0].Role == "system" {
			withGuide := append([]llm.Message(nil), req.Messages...)
			withGuide[0].Content += diagnosticMemorySuggestionGuide
			if meter.estimate(withGuide, req.Tools) <= inputBudget {
				req.Messages = withGuide
			}
		}
		rawEstimate := EstimateRequestTokens(req.Messages, req.Tools)
		budget := &sse.ContextBudget{MemoryIDs: memoryIDs, ModelID: a.modelID, Unavailable: sensitiveContext || a.hasSensitiveValues()}
		if !budget.Unavailable {
			budget.Window = a.ContextWindow
			budget.OutputReserve = req.MaxTokens
			budget.InputEstimate = meter.scaleEstimate(rawEstimate)
			budget.ResultLimit = ResultTokenLimit(a.ContextWindow)
		}
		a.flowContextBudget = budget
		a.turn.Budget = session.TurnBudget{
			Window: budget.Window, OutputReserve: budget.OutputReserve, InputEstimate: budget.InputEstimate,
			ResultLimit: ResultTokenLimit(a.ContextWindow),
		}
		requestAudit := map[string]any{"mode": mode, "messages": len(msgs), "tools": len(req.Tools)}
		if len(memoryIDs) > 0 {
			requestAudit["memory_ids"] = memoryIDs
		}
		a.audit(ctx, audit.ActionLLMRequest, requestAudit)
		// 日 token 预算按「输入估算 + 输出预留」预扣；超出即收口，不发起请求。
		if reserveErr := a.usageTurn.Reserve(rawEstimate + req.MaxTokens); reserveErr != nil {
			a.audit(ctx, "usage_limit", map[string]any{"code": usageLimitCode(reserveErr)})
			a.flowNotice(ctx, sse.NoticeWarning, usageLimitCode(reserveErr), reserveErr.Error())
			return a.deliverFinal(ctx, reason, reserveErr.Error(), usage, "", TerminalReasonUsageLimit, toolCallsTotal, false)
		}
		// 每次模型调用有自己的消息与 invocation_id；正文先建立 part 再接收增量。
		a.beginFlowMessage(ctx)
		a.flowTurnStatus(ctx, sse.TurnRunning, "", sse.ActivityGenerating, "")
		modelStarted := time.Now()
		spanCtx, modelSpan := startModelSpan(ctx, a.modelID)
		resp, streamed, err := a.chatOnce(spanCtx, mode, req)
		// Keep sensitive observations in exactly one request, without mutating it.
		safeMessages := make([]llm.Message, len(msgs))
		for i, message := range msgs {
			safeMessages[i] = a.safeContextMessage(message)
		}
		msgs = safeMessages
		// 立即按真实用量结算，释放未被使用的预留；失败/重试路径同样结算。
		actualTokens := 0
		if resp != nil {
			actualTokens = resp.Usage.TotalTokens
		}
		a.usageTurn.Settle(actualTokens)
		usageView := tokenUsageView{model: a.modelID}
		if resp != nil {
			usageView.prompt = resp.Usage.PromptTokens
			usageView.completion = resp.Usage.CompletionTokens
			usageView.total = resp.Usage.TotalTokens
		}
		endModelSpan(modelSpan, usageView, err, time.Since(modelStarted))
		if errors.Is(ctx.Err(), context.Canceled) {
			a.interruptFlowMessage(ctx, nil)
			a.completeStep(ctx, reason, false, "已停止")
			a.turn.Token = toSessionUsage(usage)
			return "", usage, ctx.Err()
		}
		if err != nil {
			var limitErr *UsageLimitError
			if errors.As(err, &limitErr) {
				a.interruptFlowMessage(ctx, nil)
				a.audit(ctx, "usage_limit", map[string]any{"code": limitErr.Code})
				return a.deliverFinal(ctx, reason, limitErr.Error(), usage, "", TerminalReasonUsageLimit, toolCallsTotal, false)
			}
			// Recover once, before any assistant output or new tool execution.
			if !streamed && !budget.Unavailable && meter.inputLimit == 0 && len(msgs) > 2 && isContextLengthError(err) {
				a.interruptFlowMessage(ctx, err)
				a.completeStep(ctx, reason, false, "模型网关拒绝了上下文，压缩后重试")
				pinned := []llm.Message{msgs[0], {Role: "user", Content: query}}
				pinnedEstimate := meter.estimate(pinned, req.Tools)
				// Shrink the reducible part. The system prompt, question and
				// tool definitions must still fit the retry's input limit.
				meter.inputLimit = pinnedEstimate + (preparedEstimate-pinnedEstimate)*3/4
				iter--
				continue
			}
			// auto 模式：网关不支持原生 tools 时降级 shim 重试一次。
			if mode == "native" && a.ToolCalling == "auto" && isUnsupportedToolsError(err) {
				a.interruptFlowMessage(ctx, err)
				a.completeStep(ctx, reason, false, "native tools unsupported; retrying in shim mode")
				mode = "shim"
				msgs[0] = llm.Message{Role: "system", Content: a.systemPromptFor("shim") + podContext}
				continue
			}
			a.audit(ctx, audit.ActionLLMError, map[string]any{"error": err.Error(), "request_status": string(llm.ClassifyRequestStatus(err))})
			a.interruptFlowMessage(ctx, err)
			a.completeStep(ctx, reason, false, err.Error())
			// 软预算到期：走同一收口机制，用独立 context 交付部分结论。
			if errors.Is(err, context.DeadlineExceeded) && parentCtx.Err() == nil {
				return a.closeTurn(parentCtx, msgs, usage, toolCallsTotal, TerminalReasonTimeout, meter)
			}
			message := modelFailureMessage(err)
			a.EmitCritical(Message{Source: SourceAgent, Type: MessageTypeError, Payload: message})
			a.flowNotice(ctx, sse.NoticeError, "MODEL_REQUEST_FAILED", message)
			a.turn.TerminalReason = TerminalReasonModelFailed
			// 模型失败也要交付可读中文结论（写回历史），英文原文只回给调用方记日志。
			answer, deliveredUsage, _ := a.deliverFinal(ctx, nil, message, usage, "", TerminalReasonModelFailed, toolCallsTotal, true)
			return answer, deliveredUsage, err
		}
		a.audit(ctx, audit.ActionLLMResponse, map[string]any{"usage": resp.Usage, "toolCalls": len(resp.ToolCalls), "stream": streamed, "finish_reason": resp.FinishReason, "request_status": string(llm.RequestSuccess)})
		usage = addUsage(usage, resp.Usage)
		if resp.Usage.PromptTokens > 0 {
			meter.observe(rawEstimate, resp.Usage.PromptTokens)
			if !budget.Unavailable {
				actual := *budget
				actual.InputActual = resp.Usage.PromptTokens
				a.flowContextBudget = &actual
				a.turn.Budget.InputActual = resp.Usage.PromptTokens
				a.flowTurnStatus(ctx, sse.TurnRunning, "", sse.ActivityGenerating, "")
			}
		}

		step, err := a.parseStep(mode, resp)
		if finalPass {
			// 收口轮 tools=None：无论模型返回什么都按文本答案交付，不再执行工具。
			text := strings.TrimSpace(resp.Content)
			if mode == "shim" && err == nil && step.answer != "" {
				text = step.answer
			}
			if toolCallMarkupOnly(text) {
				a.audit(ctx, "turn_closing_markup", map[string]any{"finish_reason": resp.FinishReason})
				text = ""
			}
			step, err = llmStep{answer: text}, nil
		}
		if err != nil {
			message := "模型输出无法解析（MODEL_RESPONSE_INVALID），本轮已终止；请重试或更换模型。"
			a.audit(ctx, audit.ActionLLMError, map[string]any{"error": err.Error(), "request_status": string(llm.RequestError)})
			a.EmitCritical(Message{Source: SourceAgent, Type: MessageTypeError, Payload: message})
			a.completeFlowMessage(ctx, sse.PurposePending, "", err)
			a.flowNotice(ctx, sse.NoticeError, "MODEL_RESPONSE_INVALID", message)
			a.completeStep(ctx, reason, false, err.Error())
			a.turn.TerminalReason = "MODEL_RESPONSE_INVALID"
			answer, deliveredUsage, _ := a.deliverFinal(ctx, nil, message, usage, resp.FinishReason, "MODEL_RESPONSE_INVALID", toolCallsTotal, true)
			return answer, deliveredUsage, err
		}
		// 无 tool_call 即终态：空 content 按 finish_reason 替换为面向用户固定文案并写回历史。
		if len(step.calls) == 0 {
			// V4 P2：本轮有成功写入但尚未回读验证时，强制一轮回读后再收口。
			// 收口轮/最后一轮迭代不拦截（回合交付契约优先），改为在答案中披露待验证项。
			if len(pendingVerify) > 0 && !verifyForced && !finalPass {
				verifyForced = true
				targets := make([]string, 0, len(pendingVerify))
				for _, t := range pendingVerify {
					target := t.Kind + " " + t.Name
					if t.Namespace != "" {
						target += "（namespace " + t.Namespace + "）"
					}
					targets = append(targets, target)
				}
				a.audit(ctx, "turn_verify_required", map[string]any{"targets": targets})
				a.completeStep(ctx, reason, true, "verify_required")
				a.completeFlowMessage(ctx, sse.PurposeCommentary, strings.TrimSpace(resp.Content), nil)
				msgs = append(msgs, llm.Message{Role: "assistant", Content: resp.Content})
				msgs = append(msgs, llm.Message{Role: "user", Content: "平台验证要求（change/create 后强制 verify）：以下写操作本轮已成功提交但尚未回读验证：" + strings.Join(targets, "、") + "。请先用只读工具回读这些目标的当前状态，再输出最终结论；就绪不等于全程无中断。缺少验证权限时，列出已知事实与待验证项，不要宣布完成。"})
				continue
			}
			answer, terminalReason := step.answer, ""
			if answer == "" {
				switch {
				case closingReason != "":
					answer, terminalReason = budgetClosingMessage(closingReason, toolCallsTotal), closingReason
				case resp.FinishReason == "content_filter" || resp.FinishReason == "refusal":
					answer, terminalReason = emptyAnswerMessage(resp.FinishReason), TerminalReasonEmptyResponse
				case iter == a.MaxIterations-1:
					answer, terminalReason = budgetClosingMessage(TerminalReasonMaxIterations, toolCallsTotal), TerminalReasonMaxIterations
				default:
					answer, terminalReason = emptyAnswerMessage(resp.FinishReason), TerminalReasonEmptyResponse
				}
			}
			a.completeStep(ctx, reason, true, a.redactSensitive(summarizeReason(mode, resp)))
			// 最终回答只经 service 的 answer 事件推送一次，避免 UI 重复渲染。
			return a.deliverFinal(ctx, nil, answer, usage, resp.FinishReason, terminalReason, toolCallsTotal, false)
		}
		a.completeStep(ctx, reason, true, summarizeReason(mode, resp))
		// 有工具调用时本次模型调用正文收敛为 commentary（过程说明不消失）。
		commentary := ""
		if mode == "native" {
			if streamed || resp != nil {
				commentary = a.redactSensitive(strings.TrimSpace(resp.Content))
			}
		}
		a.completeFlowMessage(ctx, sse.PurposeCommentary, commentary, nil)

		// 记录 assistant 消息（native 带 tool_calls，shim 带 JSON）。
		if mode == "native" {
			msgs = append(msgs, llm.Message{Role: "assistant", Content: resp.Content, ToolCalls: step.calls})
		} else {
			msgs = append(msgs, llm.Message{Role: "assistant", Content: step.rawJSON})
		}

		for _, c := range step.calls {
			if c.Name == "ask_user_question" {
				step.calls = []llm.ToolCall{c}
				if mode == "native" {
					msgs[len(msgs)-1].ToolCalls = step.calls
				}
				break
			}
		}
		// 批量审批：native 模式下一轮返回 2+ 写工具调用时，合并为一次确认。
		batchApproved, batchDeclined, batchApprovalID := a.batchApprove(ctx, step.calls)
		answered := map[string]bool{}
		// Divide only inline preview space. Each tool can still execute under
		// the existing approval and tool-call limits.
		previewBytes := max(1, min(a.ResultMaxBytes, min(a.TurnMaxBytes, inputBudget/4)/max(1, len(step.calls))))

		for _, call := range step.calls {
			if errors.Is(ctx.Err(), context.Canceled) {
				break
			}
			if toolCallsTotal >= a.MaxToolCalls {
				// 预算耗尽不是失败退出：下一轮 tools=None 收口，交付可读结论。
				closingReason = TerminalReasonMaxToolCalls
				break
			}
			toolCallsTotal++
			a.turn.ToolCalls = toolCallsTotal
			failureKey := normalizedFailureKey(call)
			var tr tools.ToolResult
			toolExecuted := false
			writeWasUnknown := a.unknownWrite
			// P1.8: 工具调用 Step（参数在落库前由 Store 统一脱敏）。
			safeCallArgs := a.safeArguments(call.Arguments)
			toolStep := a.beginStep(ctx, session.StepTool, call.Name, string(safeCallArgs))
			started := time.Now()
			risk := a.toolRisk(call)
			// 工具卡从开始到结果共用同一个 tool_call_id；重试会产生新的 ID。
			flowTool := &sse.ToolCall{
				ToolCallID: call.ID, TurnID: a.turn.ID, StepID: toolStep.ID,
				MessageID: a.flowLastMessageID, Name: call.Name, ContractVersion: tools.CatalogVersion,
				Params: string(safeCallArgs), TargetSummary: toolTargetSummary(call.Name, safeCallArgs), Status: sse.ToolStarted,
				Risk: risk, StartedAt: &started,
			}
			if batchApproved[call.ID] || batchDeclined[call.ID] {
				flowTool.ApprovalID = batchApprovalID
			}
			a.flowTool(ctx, flowTool)
			flowTool.Status = sse.ToolRunning
			a.flowTool(ctx, flowTool)
			readonly := false
			if tool, exists := a.Tools.Lookup(call.Name); exists {
				readonly = tool.IsReadOnly(call.Arguments) && !a.toolHasShell(tool, call.Arguments)
			}
			switch {
			case readonlyDone[failureKey]:
				// 成功的只读调用同样拦：结果已在上下文里，重复调用只烧预算。
				a.turn.SynonymRetries++
				tr = tools.ResultErrorWithCode(tools.ErrorUnsupported,
					"本会话已用完全相同参数调用过该工具且已成功，结果已在上方；请换工具或改参数继续调查。")
			case failedToolCalls[failureKey] > 0 && (!retryableFailures[failureKey] || failedToolCalls[failureKey] >= 2):
				// 同一工具、同一参数已经失败过，禁止原样重试；
				// 让 LLM 更换参数或选择替代工具，避免耗尽工具调用预算。
				a.turn.SynonymRetries++
				tr = tools.ResultErrorWithCode(tools.ErrorUnsupported,
					"本会话已用完全相同参数调用过该工具且未成功；请换工具或改参数继续调查，不要原样重试。")
			case batchDeclined[call.ID]:
				// 批量拒绝：直接返回拒绝结果，不走 executeTool。
				key := declineKey(call.Name, safeCallArgs)
				total := a.Session.Declined(key)
				tr = tools.ResultError(a.formatDeclinedMsg(call.Name, key, total))
			default:
				if tool, ok := a.Tools.Lookup(call.Name); ok {
					// 只读工具没有审批短路，错误可以安全按签名熔断；
					// 写工具的审批拒绝仍由原有拒绝计数处理。
					toolExecuted = tool.IsReadOnly(call.Arguments)
				}
				toolCtx := audit.WithOperation(ctx, audit.Operation{SessionID: a.Session.ID, TurnID: a.turn.ID, StepID: toolStep.ID})
				tr = a.executeTool(toolCtx, call, batchApproved[call.ID], flowTool)
			}
			if tr.Deferred != nil {
				if a.suspendTool == nil {
					return "", usage, errors.New("platform continuation handler unavailable")
				}
				safe := make([]llm.Message, len(msgs))
				copy(safe, msgs)
				for i := range safe {
					safe[i].Content = a.redactSensitive(safe[i].Content)
					safe[i].ToolCalls = append([]llm.ToolCall(nil), safe[i].ToolCalls...)
					for j := range safe[i].ToolCalls {
						safe[i].ToolCalls[j].Arguments = a.safeArguments(safe[i].ToolCalls[j].Arguments)
					}
				}
				safeCall := call
				safeCall.Arguments = a.safeArguments(call.Arguments)
				if err := a.suspendTool(ctx, safeCall, *tr.Deferred, safe, max(1, a.MaxIterations-iter-1)); err != nil {
					return "", usage, err
				}
				a.suspended = true
				return "", usage, ErrToolSuspended
			}
			feedback := failureFeedback(tr, readonly)
			presentation := tools.Present(tr)
			code := presentation.ErrorCode
			retryableFailures[failureKey] = readonly && (code == tools.ErrorTimeout || code == tools.ErrorClusterUnavailable)
			durationMs := time.Since(started).Milliseconds()
			ok := presentation.Ok
			if tr.Truncated {
				a.turn.TruncatedTools++
			}
			if !ok && code != "" {
				if a.turn.FailureCounts == nil {
					a.turn.FailureCounts = map[string]int{}
				}
				a.turn.FailureCounts[code]++
			}
			if ok {
				trackVerification(call, tr, pendingVerify)
			}
			// P7.4：摘要/形态/耗时/风险在本次执行时一次性计算，事件流与落库共用。
			summary := a.redactSensitive(tools.ToolSummary(tr.Text))
			displayType := presentation.DisplayType
			toolStep.ErrorCode = presentation.ErrorCode
			a.completeStep(ctx, toolStep, ok, truncateText(a.redactSensitive(tr.Text), 240))
			// P1.8: 工具结果观察 Step（成功 done / 失败 failed）。
			observe := a.beginStep(ctx, session.StepObserve, call.Name, "")
			safeData := a.safeStructured(tr.Data)
			// D7 证据完整性：被拒/未执行的调用同样必须留下完整 invocation，
			// 不能因为没跑命令就丢掉命令块。
			invocation := presentation.Command
			if invocation == "" {
				invocation = invocationFor(call.Name, safeCallArgs)
			}
			safeCommand := a.redactSensitive(invocation)
			safeStdout := a.redactSensitive(presentation.Stdout)
			safeStderr := a.redactSensitive(presentation.Stderr)
			observe.Data = safeData
			observe.Summary = summary
			observe.DisplayType = displayType
			observe.DurationMs = durationMs
			observe.Risk = risk
			observe.Command = safeCommand
			observe.Stdout = safeStdout
			observe.Stderr = safeStderr
			observe.ExitCode = presentation.ExitCode
			observe.ErrorCode = presentation.ErrorCode
			a.completeStep(ctx, observe, ok, truncateText(a.redactSensitive(tr.Text), 240))
			// 工具卡终态：成功/失败/拒绝/未知 明确区分；失败工具不使整轮失败。
			finished := time.Now()
			flowTool.Status = sse.ToolSucceeded
			if !ok {
				switch {
				case batchDeclined[call.ID], a.declinedResult(tr.Text), presentation.Status == tools.ToolStatusDenied:
					flowTool.Status = sse.ToolDenied
				case tr.ErrorCode == tools.ErrorSubmissionUnknown || (!writeWasUnknown && a.unknownWrite):
					flowTool.Status = sse.ToolUnknown
				default:
					flowTool.Status = sse.ToolFailed
				}
			}
			flowTool.ResultStatus = presentation.Status
			flowTool.ResultClass = tools.ResultClass(presentation)
			flowTool.Ok = &ok
			flowTool.Result = truncateText(a.redactSensitive(tr.Text), 2000)
			flowTool.Summary = summary
			flowTool.DisplayType = displayType
			flowTool.DurationMs = durationMs
			flowTool.Risk = risk
			flowTool.Command = safeCommand
			flowTool.Stdout = safeStdout
			flowTool.Stderr = safeStderr
			flowTool.ExitCode = presentation.ExitCode
			flowTool.ErrorCode = presentation.ErrorCode
			flowTool.Data = safeData
			flowTool.FinishedAt = &finished
			if !ok {
				if presentation.ErrorCode == "" {
					flowTool.Error = "工具执行失败"
				} else {
					flowTool.Error = presentation.ErrorCode
				}
			}
			a.flowTool(ctx, flowTool)
			if ok && readonly {
				readonlyDone[failureKey] = true
			}
			// 能力拒绝（UNSUPPORTED / POLICY_DENIED / TARGET_ISOLATION_DENIED）首次即停同义重试：
			// 它们与 RBAC 拒绝一样是确定性结果，重试不会改变结论。
			if !ok && (toolExecuted || presentation.Status == tools.ToolStatusDenied ||
				code == tools.ErrorRBACDenied || code == tools.ErrorScopeDenied || code == tools.ErrorAuthentication ||
				code == tools.ErrorUnsupported || code == tools.ErrorPolicyDenied || code == tools.ErrorTargetIsolation) {
				failedToolCalls[failureKey]++
			}
			text := a.resultForModel(ctx, call, tr, previewBytes)
			sensitiveContext = sensitiveContext || tr.ModelOnly != nil
			if feedback != "" {
				text += "\nTool failure guidance: " + feedback
			}
			safeText, safeTruncated := tools.MarshalSafe(tr, a.ResultMaxBytes)
			safeText = a.redactSensitive(safeText)
			toolContent, sessionContent := text, safeText
			var observation *session.PodObservation
			if ok && toolExecuted && call.Name == "get_resource" {
				observation = a.podObservation(safeData)
			}
			if mode == "native" {
				msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: call.ID, Content: toolContent})
				answered[call.ID] = true
				a.Session.AddMessage(session.Message{
					Role: "tool", Type: "tool-call-response", Name: call.Name, ContractVersion: tools.CatalogVersion, ResultStatus: presentation.Status, ResultClass: flowTool.ResultClass, ToolCallID: call.ID,
					Content: sessionContent, Arguments: safeCallArgs, Data: safeData, Ok: &ok,
					PodObservation: observation,
					Summary:        summary, DisplayType: displayType, DurationMs: durationMs, Risk: risk,
					Command: safeCommand, Stdout: safeStdout, Stderr: safeStderr,
					ExitCode: presentation.ExitCode, ErrorCode: presentation.ErrorCode,
				})
			} else {
				modelObs := fmt.Sprintf("工具 %s 返回：\n%s", call.Name, toolContent)
				sessionObs := fmt.Sprintf("工具 %s 返回：\n%s", call.Name, sessionContent)
				msgs = append(msgs, llm.Message{Role: "user", Content: modelObs})
				a.Session.AddMessage(session.Message{
					Role: "user", Type: "tool-call-response", Name: call.Name, ContractVersion: tools.CatalogVersion, ResultStatus: presentation.Status, ResultClass: flowTool.ResultClass, ToolCallID: call.ID,
					Content: a.redactSensitive(sessionObs), Arguments: safeCallArgs, Data: safeData, Ok: &ok,
					PodObservation: observation,
					Summary:        summary, DisplayType: displayType, DurationMs: durationMs, Risk: risk,
					Command: safeCommand, Stdout: safeStdout, Stderr: safeStderr,
					ExitCode: presentation.ExitCode, ErrorCode: presentation.ErrorCode,
				})
			}
			a.EmitCritical(Message{Source: SourceAgent, Type: MessageTypeToolCallResponse, Payload: map[string]any{
				"name": call.Name, "resultStatus": presentation.Status, "resultClass": flowTool.ResultClass,
				"text": safeText, "truncated": safeTruncated, "ok": ok,
				"summary": summary, "data": safeData, "durationMs": durationMs, "risk": risk,
				"displayType": displayType, "errorCode": presentation.ErrorCode,
				"command": safeCommand, "stdout": safeStdout,
				"stderr": safeStderr, "exitCode": presentation.ExitCode,
			}})
			// 写工具失败/被拒：停止执行本批剩余写调用，把决策交回模型。
			if !toolExecuted && !ok {
				break
			}
		}
		// Complete the protocol batch without executing skipped operations.
		if mode == "native" {
			for _, pending := range step.calls {
				if !answered[pending.ID] {
					msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: pending.ID, Content: "NOT EXECUTED: an earlier tool failure, refusal or cancellation stopped this batch. Do not assume this operation was applied."})
				}
			}
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", usage, ctx.Err()
	}
	if parentCtx.Err() == nil {
		return a.closeTurn(parentCtx, msgs, usage, toolCallsTotal, TerminalReasonMaxIterations, meter)
	}
	message := budgetClosingMessage(TerminalReasonMaxIterations, toolCallsTotal)
	answer, deliveredUsage, _ := a.deliverFinal(ctx, nil, message, usage, "", TerminalReasonMaxIterations, toolCallsTotal, true)
	return answer, deliveredUsage, fmt.Errorf("agent exceeded max iterations (%d)", a.MaxIterations)
}

func toolCallFailureKey(call llm.ToolCall) string {
	return call.Name + "\x00" + strings.TrimSpace(string(call.Arguments))
}

// toolRisk 返回一次工具调用的风险等级（P7.4 工具卡头部展示 / 落库）。
// 查不到工具时返回空串：风险展示退化为不显示，安全边界仍由 Tool.Risk 在审批链路强校验。
func (a *Agent) toolRisk(call llm.ToolCall) string {
	if a.Tools == nil {
		return ""
	}
	t, ok := a.Tools.Lookup(call.Name)
	if !ok {
		return ""
	}
	return string(t.Risk(call.Arguments))
}

// chatOnce 调用一次 LLM 补全（Agent 循环唯一入口）：
//   - native 模式且客户端支持流式（llm.StreamClient）→ ChatStream，
//     content 增量实时 Emit 到消息总线（Source=SourceModel，UI 逐 token 渲染）；
//   - shim 模式（内部 JSON 协议）不流式，避免向 UI 泄漏中间 JSON；
//   - 流式失败且尚未发出任何增量 → 回退非流式 Chat（复用其 429/5xx 重试），
//     保证兼容不支持 stream 的网关。
//
// 返回 streamed 标记本次是否走了流式路径（供审计）。
func (a *Agent) chatOnce(ctx context.Context, mode string, req llm.ChatRequest) (*llm.ChatResponse, bool, error) {
	if typed, ok := a.LLM.(llm.TypedStreamClient); mode == "native" && ok {
		return a.chatOnceTyped(ctx, typed, req)
	}
	sc, canStream := a.LLM.(llm.StreamClient)
	if mode != "native" || !canStream {
		resp, err := a.LLM.Chat(ctx, req)
		return resp, false, err
	}
	received := false
	var pending strings.Builder
	resp, err := sc.ChatStream(ctx, req, func(delta string) {
		if delta == "" {
			return
		}
		received = true
		pending.WriteString(delta)
		// 真实增量：安全模式下逐段进入同一输出管道；敏感值在场时抑制实时释放。
		if !a.hasSensitiveValues() {
			a.flowDelta(ctx, a.flowTextPartID(), delta)
		}
	})
	if err != nil && !received {
		if isContextLengthError(err) {
			return resp, false, err
		}
		// 流式失败且未发出任何增量：回退非流式 Chat（自带重试），避免双倍 LLM 调用。
		a.audit(ctx, "stream_fallback", map[string]any{"reason": err.Error()})
		if reserveErr := a.reserveFallback(req, resp); reserveErr != nil {
			return nil, false, reserveErr
		}
		resp, err = a.LLM.Chat(ctx, req)
		return resp, false, err
	}
	if err != nil && received {
		// 流式中途失败但已发出增量：返回已累积的部分响应（可能有损），不再重试避免重复输出。
		a.audit(ctx, "stream_partial", map[string]any{"reason": err.Error()})
	}
	if resp != nil && len(resp.ToolCalls) == 0 && pending.Len() > 0 {
		if !a.hasSensitiveValues() {
			a.Emit(Message{Source: SourceModel, Type: MessageTypeText, Payload: pending.String()})
		}
	}
	return resp, true, err
}

func (a *Agent) reserveFallback(req llm.ChatRequest, previous *llm.ChatResponse) error {
	actual := 0
	if previous != nil {
		actual = previous.Usage.TotalTokens
	}
	a.usageTurn.Settle(actual)
	return a.usageTurn.Reserve(EstimateRequestTokens(req.Messages, req.Tools) + req.MaxTokens)
}

func (a *Agent) chatOnceTyped(ctx context.Context, sc llm.TypedStreamClient, req llm.ChatRequest) (*llm.ChatResponse, bool, error) {
	received := false
	var pending strings.Builder
	var think strings.Builder
	resp, err := sc.ChatStreamEvents(ctx, req, func(ev llm.StreamEvent) {
		switch ev.Type {
		case llm.StreamReasoningDelta:
			if ev.Text == "" {
				return
			}
			think.WriteString(ev.Text)
			if !a.hasSensitiveValues() {
				a.Emit(Message{Source: SourceModel, Type: MessageTypeReasoningDelta, Payload: ev.Text})
				// reasoning 为独立 part，仅在提供方实际返回可展示内容时创建。
				partID := a.ensureReasoningPart(ctx)
				a.flowDelta(ctx, partID, ev.Text)
			}
		case llm.StreamContentDelta:
			if ev.Text == "" {
				return
			}
			received = true
			pending.WriteString(ev.Text)
			if !a.hasSensitiveValues() {
				a.flowDelta(ctx, a.flowTextPartID(), ev.Text)
			}
		}
	})
	// 思考内容按“每轮 LLM 调用一条消息”就地落库：位置先于本轮的思考终态，
	// 也先于随后追加的工具消息。这样历史视图回放时自然得到
	// 「思考 → 工具 → 观察 → 思考 → 报告」的顺序与分组，而不是把整轮思考揉成一块。
	a.persistRoundReasoning(think.String())
	if err != nil && !received {
		if isContextLengthError(err) {
			return resp, false, err
		}
		a.audit(ctx, "stream_fallback", map[string]any{"reason": err.Error()})
		if reserveErr := a.reserveFallback(req, resp); reserveErr != nil {
			return nil, false, reserveErr
		}
		resp, err = a.LLM.Chat(ctx, req)
		return resp, false, err
	}
	if err != nil && received {
		a.audit(ctx, "stream_partial", map[string]any{"reason": err.Error()})
	}
	if resp != nil && len(resp.ToolCalls) == 0 && pending.Len() > 0 {
		if !a.hasSensitiveValues() {
			a.Emit(Message{Source: SourceModel, Type: MessageTypeText, Payload: pending.String()})
		}
	}
	return resp, true, err
}

// persistRoundReasoning 把一轮 LLM 调用累积的思考内容写成一条会话消息。
// 就地追加（而不是等整轮结束再插到报告之前）是历史视图保持顺序与分组的前提：
// 消息在 sess.Messages 中的位置，就是它在回合中的位置。
func (a *Agent) persistRoundReasoning(text string) {
	text = strings.TrimSpace(text)
	if text == "" || a.Session == nil {
		return
	}
	a.Session.AddMessage(session.Message{Role: "assistant", Type: "reasoning", Content: a.redactSensitive(text)})
}

// llmStep 是一轮 LLM 输出的解析结果。
type llmStep struct {
	answer  string
	calls   []llm.ToolCall
	rawJSON string // shim 模式的原始 JSON（回传下一轮）
}

// ensureToolCallIDs 落实 07「缺少模型 ID 时由 Runtime 分配并先持久化」：
// 模型未下发调用标识时，按当前 turn 与本轮调用序号分配稳定的 Runtime ID。
// 同一 turn 内同一序号重复解析得到同一标识，因此恢复/重试不会产生第二笔
// 执行；该标识随工具结果消息一同持久化，旧检查点仍只读原有关联。
func (a *Agent) ensureToolCallIDs(calls []llm.ToolCall) []llm.ToolCall {
	out := make([]llm.ToolCall, len(calls))
	copy(out, calls)
	turnID := ""
	if a.turn != nil {
		turnID = a.turn.ID
	}
	for i := range out {
		if strings.TrimSpace(out[i].ID) == "" {
			out[i].ID = fmt.Sprintf("runtime-%s-%d", turnID, i)
		}
	}
	return out
}

// parseStep 解析一轮 LLM 输出：native 读 ToolCalls，shim 解析 JSON action/answer。
func (a *Agent) parseStep(mode string, resp *llm.ChatResponse) (llmStep, error) {
	if mode == "native" {
		if len(resp.ToolCalls) == 0 {
			return llmStep{answer: strings.TrimSpace(resp.Content)}, nil
		}
		return llmStep{calls: a.ensureToolCallIDs(resp.ToolCalls)}, nil
	}
	out, err := parseShimOutput(resp.Content)
	if err != nil {
		return llmStep{}, err
	}
	step := llmStep{rawJSON: resp.Content}
	if strings.TrimSpace(out.Answer) != "" {
		step.answer = strings.TrimSpace(out.Answer)
		return step, nil
	}
	if out.Action == nil || strings.TrimSpace(out.Action.Name) == "" {
		return llmStep{}, fmt.Errorf("shim output has neither answer nor action: %s", resp.Content)
	}
	argsRaw, err := json.Marshal(out.Action.Arguments)
	if err != nil {
		return llmStep{}, fmt.Errorf("marshal shim arguments: %w", err)
	}
	step.calls = []llm.ToolCall{{ID: "call_shim", Name: out.Action.Name, Arguments: argsRaw}}
	return step, nil
}

// maxDeclinesBeforeBlock 是同签名写操作被用户拒绝达到多少次后，直接硬拦截并要求换方案。
// 阈值设置为 2：第一次"用户可能在犹豫，给出替代方案"；第二次"用户明确反对，绝对不能再问同一个动作"。
const maxDeclinesBeforeBlock = 2

// declineKey 构造拒绝计数 key，对 kubectl 工具做命令归一化：
// 忽略 flag 顺序、忽略 --force/--grace-period/2>/dev/null/|| true 等修饰性差异。
// 防止 LLM 用"加个 --force"绕过拒绝闸门。
// 结构化工具的 key 直接用原始 JSON arguments（同操作 = 同 JSON = 同 key）。
func declineKey(toolName string, args json.RawMessage) string {
	if toolName != "kubectl" {
		return toolName + ":" + string(args)
	}
	// 提取 command 字段。
	var raw struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &raw); err != nil || raw.Command == "" {
		return toolName + ":" + string(args)
	}
	return toolName + ":" + normalizeKubectlCommand(raw.Command)
}

// normalizeKubectlCommand 归一化 kubectl 命令字符串：
// 提取 verb + resource + name + namespace，忽略 flag 顺序和修饰性 flag。
var modifierFlags = map[string]bool{
	"--force": true, "--grace-period": true, "--timeout": true,
	"--now": true, "--wait": true, "--cascade": true,
	"--dry-run": true, "--server-side": true, "--field-manager": true,
}

func normalizeKubectlCommand(cmd string) string {
	tokens := strings.Fields(cmd)
	if len(tokens) < 2 {
		return cmd
	}
	// 提取核心部分：verb + resource + name + --namespace/-n
	var verb, resource, name, ns string
	var modifiers []string
	skipNext := false
	for i := 1; i < len(tokens); i++ { // skip "kubectl"
		tok := tokens[i]
		if skipNext {
			skipNext = false
			continue
		}
		if tok == "-n" || tok == "--namespace" {
			if i+1 < len(tokens) {
				ns = tokens[i+1]
			}
			skipNext = true
			continue
		}
		if strings.HasPrefix(tok, "--namespace=") {
			ns = tok[len("--namespace="):]
			continue
		}
		if strings.HasPrefix(tok, "-n=") {
			ns = tok[len("-n="):]
			continue
		}
		if modifierFlags[tok] || strings.HasPrefix(tok, "--force") ||
			strings.HasPrefix(tok, "--grace-period") || strings.HasPrefix(tok, "--timeout") {
			if strings.Contains(tok, "=") {
				modifiers = append(modifiers, tok)
				continue
			}
			skipNext = true
			continue
		}
		if verb == "" && !strings.HasPrefix(tok, "-") {
			verb = tok
			continue
		}
		if resource == "" && !strings.HasPrefix(tok, "-") {
			resource = tok
			continue
		}
		if name == "" && !strings.HasPrefix(tok, "-") {
			name = tok
			continue
		}
		// 其他 flags 收集（有序）
		modifiers = append(modifiers, tok)
	}
	parts := []string{verb, resource}
	if name != "" {
		parts = append(parts, name)
	}
	if ns != "" {
		parts = append(parts, "-n", ns)
	}
	// 修饰性 flag 不纳入 key（排序后忽略）
	_ = modifiers
	return strings.Join(parts, " ")
}

// batchApprove 在 native 模式下收集一轮 LLM 返回的所有待审批调用，
// 如果有 2+ 个需要审批的调用，合并为一次确认。
// 返回 approved/declined 两个 set（以 call.ID 为 key）。
// approved 中的 call 在 executeTool 中跳过单独审批；
// declined 中的 call 在 executeTool 前直接返回拒绝结果。
// 借鉴 kubectl-ai conversation.go L757-794 的批量收集 + 统一审批。
func (a *Agent) toolHasShell(t tools.Tool, args json.RawMessage) bool {
	if s, ok := t.(tools.ShellSyntaxAware); ok {
		return s.HasShellSyntax(args)
	}
	return false
}

// approvalDetail 是审批决策结果，附带 Authorization Grant 命中信息（仅审计用）。
type approvalDetail struct {
	decision    approval.Decision
	grant       *approval.Grant
	matchReason string
	guard       *approval.GuardResult
}

// guardFor 取工具自己给出的门禁要素并交给 Code Guard（三期 R4.2）。
// 未实现 tools.GuardPlanner 的工具返回 nil：它们的闸门仍是
// IsReadOnly / Risk / IsForbiddenCommand 这套二期既有链路。
func (a *Agent) guardFor(t tools.Tool, args json.RawMessage) *approval.GuardResult {
	gp, ok := t.(tools.GuardPlanner)
	if !ok {
		return nil
	}
	req, ok := gp.GuardRequest(args)
	if !ok {
		return nil
	}
	result := approval.CodeGuard(req)
	return &result
}

// grantRequestFor 构建当前工具调用的授权请求上下文。
// kubectl 工具从 command 文本提取 operation/kind/name/namespace；
// 结构化工具以工具名作为 operation，并从参数中取 kind/name/namespace。
// 含 shell 语法或无法可靠解析的命令标记 Shell=true，永不出现在授权匹配里。
func (a *Agent) grantRequestFor(t tools.Tool, args json.RawMessage) approval.GrantRequest {
	req := approval.GrantRequest{
		Cluster: a.Session.Cluster,
		Risk:    t.Risk(args),
	}
	if a.hasSensitiveValues() {
		// 当前轮已经看到过 Secret 原值时，禁止把后续调用折叠成可复用授权，
		// 防止敏感值进入会话授权记录或后续自动执行。
		req.NoGrant = true
	}
	if a.toolHasShell(t, args) {
		req.Shell = true
	}
	req.Operation = t.Name()
	if req.Operation != "kubectl" {
		var argsView map[string]any
		_ = json.Unmarshal(args, &argsView)
		if v, ok := argsView["kind"].(string); ok {
			req.Kind = v
		}
		if v, ok := argsView["name"].(string); ok {
			req.Name = v
		}
		if v, ok := argsView["namespace"].(string); ok && v != "" {
			req.Namespace = v
		}
		if req.Namespace == "" {
			req.Namespace = a.Session.Namespace
		}
		// 工具自己声明授权目标时以工具为准：入参里没有 kind/name 的工具
		// （如 create_resource 从 manifest 里解析）若留空 Kind，会让一条 MEDIUM 授权
		// 覆盖同风险档的任意调用；无法收敛到单一目标时直接禁用授权。
		if gt, ok := t.(tools.GrantTargeter); ok {
			kind, name, namespace, okTarget := gt.GrantTarget(args)
			if !okTarget {
				req.NoGrant = true
				return req
			}
			req.Kind, req.Name, req.Namespace = kind, name, namespace
			if req.Namespace == "" {
				req.Namespace = a.Session.Namespace
			}
		}
		return req
	}
	var raw struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &raw); err != nil || raw.Command == "" {
		req.Shell = true
		return req
	}
	target := approval.ParseCommandTarget(raw.Command)
	if target.Operation == "" {
		req.Shell = true // 无法可靠解析 → 排除授权匹配
		return req
	}
	req.Operation = target.Operation
	req.Kind = target.Kind
	req.Name = target.Name
	req.Namespace = target.Namespace
	if req.Namespace == "" {
		req.Namespace = a.Session.Namespace
	}
	return req
}

// matchedGrant 返回会话中第一条匹配当前调用的结构化授权记录，没有则 nil。
func (a *Agent) matchedGrant(t tools.Tool, args json.RawMessage) *approval.Grant {
	if a.Session == nil {
		return nil
	}
	return a.Session.FindGrant(a.grantRequestFor(t, args))
}

// approvalDecisionDetail 先走统一 ApprovalPolicy，再叠加 Phase D 的
// Authorization Grant 命中判断：仅当策略要求审批且会话中有匹配授权时
// 才降级为 auto。Shell / HIGH / CRITICAL 永不匹配授权。
func (a *Agent) approvalDecisionDetail(ctx context.Context, t tools.Tool, args json.RawMessage) approvalDetail {
	// 命中人工签发的只读租约时不再逐次审批：租约由执行器在每条命令上复核目标、
	// 权限、次数与硬拒绝，这里不放宽任何写入门禁与 Code Guard。
	preparedAuto := false
	if pa, ok := t.(tools.PreparedAutoApproval); ok {
		preparedAuto = pa.AllowsPreparedAuto(ctx, args)
	}
	in := approval.Input{ReadOnly: t.IsReadOnly(args), Risk: t.Risk(args)}
	if a.toolHasShell(t, args) {
		in.Shell = true
	}
	if mandatory, ok := t.(tools.MandatoryHumanApproval); ok && !preparedAuto {
		in.RequireHuman = mandatory.RequiresHumanApproval(args)
	}
	if !preparedAuto {
		if prepared, ok := t.(tools.PreparedHumanApproval); ok && prepared.RequiresHumanApprovalPrepared(ctx, args) {
			in.RequireHuman = true
		}
	}
	if preparedAuto {
		in.ReadOnly = true
		in.RequireHuman = false
	}
	// 敏感读取的显式配置授权（agent.secret.read_approval=auto）：仍然是敏感读取，
	// 只是不需要逐次真人审批；它单独走 DecisionSensitiveAuto，不混进普通只读。
	if sensitive, ok := t.(tools.SensitiveReadAware); ok && sensitive.SensitiveReadAuto(args) {
		in.SensitiveAuto = true
	}
	guard := a.guardFor(t, args)
	if guard != nil {
		in.Denied = guard.Denied()
	}
	if a.ApprovalPolicy == nil {
		a.ApprovalPolicy = &approval.Policy{Mode: approval.ModeStrict, RequireApproval: true}
	}
	d := approvalDetail{decision: a.ApprovalPolicy.Evaluate(in), guard: guard}
	if d.decision != approval.DecisionRequireApproval {
		switch {
		case preparedAuto && d.decision == approval.DecisionAuto:
			d.matchReason = "readonly_lease"
		case d.decision == approval.DecisionSensitiveAuto:
			d.matchReason = "policy_sensitive_auto"
		default:
			d.matchReason = "policy_not_require"
		}
		return d
	}
	if g := a.matchedGrant(t, args); g != nil && !in.RequireHuman && !in.Shell {
		d.decision = approval.DecisionAuto
		d.grant = g
		d.matchReason = "matched_grant"
		return d
	}
	d.matchReason = "no_grant"
	return d
}

// approvalDecision 保留旧签名供批量审批复用；内部已叠加授权匹配。
func (a *Agent) approvalDecision(ctx context.Context, t tools.Tool, args json.RawMessage) approval.Decision {
	return a.approvalDecisionDetail(ctx, t, args).decision
}

func (a *Agent) batchApprove(ctx context.Context, calls []llm.ToolCall) (approved, declined map[string]bool, interactionID string) {
	approved = map[string]bool{}
	declined = map[string]bool{}
	if a.decisionUnresolved || a.unknownWrite || a.Approver == nil || len(calls) < 2 {
		return // 无 approver 或少于 2 个调用，走个体审批
	}
	if a.Session != nil && a.Session.Mode == session.ModeGeneral {
		// General mode has no write/approval capability at all; never open an
		// approval card even if a tool was registered by mistake.
		return
	}
	// 收集需要审批的调用（非只读 + 未授权 + 未被硬拦截，或 shell 只读）。
	type pending struct {
		call llm.ToolCall
		tool tools.Tool
		key  string
	}
	var pendingWrites []pending
	for _, call := range calls {
		t, ok := a.Tools.Lookup(call.Name)
		if platform, ok := t.(tools.PlatformExecutionTool); ok && platform.PlatformExecution() {
			continue
		}
		if !ok || a.approvalDecision(ctx, t, call.Arguments) != approval.DecisionRequireApproval {
			continue
		}
		if checker, ok := t.(tools.ClusterAccessChecker); ok && !t.IsReadOnly(call.Arguments) {
			if err := checker.CheckClusterAccess(ctx, call.Arguments); err != nil {
				continue
			}
		}
		if err := a.scopeCheck(ctx, call); err != nil {
			continue
		}
		if mandatory, ok := t.(interface{ RequiresHumanApproval(json.RawMessage) bool }); ok && mandatory.RequiresHumanApproval(call.Arguments) {
			continue
		}
		if a.AccessScope != nil && a.AccessScope.Policy != nil && (t.Risk(call.Arguments) == model.RiskHigh || t.Risk(call.Arguments) == model.RiskCritical) {
			continue
		}
		safeArgs := a.safeArguments(call.Arguments)
		key := declineKey(call.Name, safeArgs)
		if a.Session.Approved(key) {
			continue
		}
		if a.Session.Declined(key) >= maxDeclinesBeforeBlock {
			continue // 已被硬拦截，executeTool 会处理
		}
		pendingWrites = append(pendingWrites, pending{call: call, tool: t, key: key})
	}
	if len(pendingWrites) < 2 {
		return // 0 或 1 个调用需要审批，走个体审批
	}
	// 构建合并审批面板。
	var sb strings.Builder
	sb.WriteString("将执行以下操作（请逐条确认）：")
	for i, pw := range pendingWrites {
		risk := pw.tool.Risk(pw.call.Arguments)
		fmt.Fprintf(&sb, "\n\n%d. 风险等级：%s", i+1, risk)
		safeArgs := a.safeArguments(pw.call.Arguments)
		if d, ok := pw.tool.(tools.CommandDescriber); ok {
			if cmd, change := d.Describe(pw.call.Arguments); cmd != "" {
				sb.WriteString("\n   命令：" + a.redactSensitive(cmd))
				if change != "" {
					sb.WriteString("\n   变更：" + a.redactSensitive(change))
				}
			}
		} else {
			sb.WriteString("\n   工具：" + pw.call.Name)
			sb.WriteString("\n   参数：" + string(safeArgs))
		}
	}
	sb.WriteString("\n\n是否全部执行？")
	options := []UserChoiceOption{
		{Label: "是", Value: ChoiceYes},
		{Label: "是，本次会话不再询问", Value: ChoiceYesNoAskAgain},
		{Label: "否", Value: ChoiceNo},
	}
	var choice string
	var err error
	if structured, ok := a.Approver.(StructuredApprover); ok {
		interactionID = "int_" + newID()
		ids := make([]string, 0, len(pendingWrites))
		for _, pw := range pendingWrites {
			ids = append(ids, pw.call.ID)
		}
		if a.Flow != nil && a.turn != nil {
			for _, pw := range pendingWrites {
				a.flowTool(ctx, &sse.ToolCall{
					ToolCallID: pw.call.ID, TurnID: a.turn.ID, Name: pw.call.Name,
					Params: string(a.safeArguments(pw.call.Arguments)), Status: sse.ToolStarted,
					ApprovalID: interactionID,
				})
			}
			interaction := &sse.Interaction{
				InteractionID: interactionID, TurnID: a.turn.ID, ToolCallIDs: ids,
				Kind: sse.InteractionApproval, Status: sse.InteractionPending, Prompt: sb.String(),
			}
			for _, option := range options {
				interaction.Options = append(interaction.Options, sse.ChoiceOption{Label: option.Label, Value: option.Value})
			}
			a.flowInteraction(ctx, interaction)
		}
		choice, err = structured.ConfirmStructured(ctx, ApprovalRequest{
			Prompt: sb.String(), Options: options, ToolCallIDs: ids, InteractionID: interactionID,
		})
	} else {
		choice, err = a.Approver.Confirm(ctx, sb.String(), options)
	}
	if err != nil {
		// Approver 出错：不预授权，走个体审批兜底。
		return
	}
	switch choice {
	case ChoiceYesNoAskAgain:
		for _, pw := range pendingWrites {
			a.Session.AddApproved(pw.key)
			approved[pw.call.ID] = true
			grantAudit := map[string]any{"name": pw.call.Name, "choice": choice, "batch": true}
			if g, ok := approval.NewGrant(a.grantRequestFor(pw.tool, pw.call.Arguments)); ok {
				a.Session.AddGrant(g)
				grantAudit["grant_id"] = g.ID
				grantAudit["operation"] = g.Operation
				grantAudit["kind"] = g.Kind
				grantAudit["name"] = g.Name
				grantAudit["namespace"] = g.Namespace
			}
			a.audit(ctx, audit.ActionApprovalGranted, grantAudit)
		}
	case ChoiceYes:
		for _, pw := range pendingWrites {
			approved[pw.call.ID] = true
			a.audit(ctx, audit.ActionApprovalGranted, map[string]any{
				"name": pw.call.Name, "choice": choice, "batch": true,
			})
		}
	default:
		for _, pw := range pendingWrites {
			total := a.Session.AddDeclined(pw.key)
			a.Session.RemoveGrantMatching(a.grantRequestFor(pw.tool, pw.call.Arguments))
			declined[pw.call.ID] = true
			a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
				"name": pw.call.Name, "declineCount": total, "batch": true,
			})
		}
	}
	return approved, declined, interactionID
}

// executeTool 校验并执行单个工具调用；写操作先走审批（Approver）。
// batchApproved=true 时跳过个体审批（已被批量审批预授权）。
// 错误以 ToolResult 回传 LLM，不中断 Loop。
// generalAllowedTool is the explicit allowlist for local helpers available in
// general mode. Product knowledge tools arrive later through the same review.
func generalAllowedTool(name string) bool {
	switch name {
	case "ask_user_question", "update_plan", "prepare_access_request":
		return true
	default:
		return false
	}
}

func generalToolImplementation(t tools.Tool) bool {
	switch t.(type) {
	case *questionTool, *planTool, *requestDraftTool:
		return true
	default:
		return false
	}
}

func (a *Agent) executeTool(ctx context.Context, call llm.ToolCall, batchApproved bool, record *sse.ToolCall) (result tools.ToolResult) {
	// OTel 工具 span（V4 P3 D8）：span 名即工具名，input/output 脱敏后记录。
	toolSpanStarted := time.Now()
	ctx, toolSpan := startToolSpan(ctx, call.Name, truncateText(a.redactSensitive(string(call.Arguments)), 512))
	defer func() {
		p := tools.Present(result)
		endToolSpan(toolSpan, call.Name, truncateText(a.redactSensitive(result.Text), 512), p.ErrorCode, p.ExitCode, p.Ok, time.Since(toolSpanStarted))
	}()
	executionStarted := false
	defer func() {
		if !executionStarted {
			a.audit(ctx, audit.ActionToolCallResponse, map[string]any{"name": call.Name, "contract_version": tools.CatalogVersion, "tool_call_id": call.ID, "status": "not_executed"})
		}
	}()
	// Persisted mode is the final dispatch boundary even if an assembly error
	// registers a cluster tool. Only local, non-cluster interaction helpers
	// are allowed in general mode; new tools default to denied.
	if a.Session != nil && a.Session.Mode == session.ModeGeneral && !generalAllowedTool(call.Name) {
		a.audit(ctx, audit.ActionToolCallRequest, map[string]any{"name": call.Name, "tool_call_id": call.ID, "arguments": a.safeArguments(call.Arguments), "reason": "general_mode_boundary"})
		return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "通用对话未开放此工具；请在已授权环境中新建集群对话。")
	}
	t, ok := a.Tools.Lookup(call.Name)
	if !ok {
		return tools.ResultError("unknown tool: " + call.Name)
	}
	if a.Session != nil && a.Session.Mode == session.ModeGeneral {
		if !generalToolImplementation(t) {
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "通用对话仅允许已审查的本地交互工具。")
		}
	}
	if provider, ok := t.(tools.AvailabilityProvider); ok {
		if av := provider.Availability(ctx); av.State != tools.AvailabilityEnabled {
			return tools.ResultErrorWithCode(tools.ErrorToolUnavailable,
				fmt.Sprintf("TOOL_UNAVAILABLE: %s 当前不可用（%s）：%s。补救：%s", call.Name, av.State, av.Reason, av.Remedy))
		}
	}
	// 参数宽容 coercion（V4 P1 §3.5）：先按 schema 类型收敛 LLM 参数再校验，
	// 而不是把 "15" 这类可无损转换的写法直接判 INVALID_ARGUMENT。
	call.Arguments = coerceToolArguments(t.InputSchema(), call.Arguments)
	if validator, ok := t.(tools.ArgumentValidator); ok {
		if err := validator.ValidateArguments(call.Arguments); err != nil {
			return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, err.Error())
		}
	}
	if a.decisionUnresolved {
		return tools.ResultError("USER_DECISION_UNRESOLVED: stop this task and report the unanswered decision")
	}
	if a.unknownWrite && (!t.IsReadOnly(call.Arguments) || a.toolHasShell(t, call.Arguments)) {
		a.audit(ctx, audit.ActionApprovalDenied, map[string]any{"name": call.Name, "reason": "previous_write_outcome_unknown"})
		return tools.ResultErrorWithCode(tools.ErrorConflict, "previous write outcome unknown; no further writes in this turn. Reconcile with authorized reads and ask a human to verify")
	}
	var argsView map[string]any
	_ = json.Unmarshal(call.Arguments, &argsView)
	safeArgsView, _ := a.redactValue(argsView).(map[string]any)
	safeCallArgs := a.safeArguments(call.Arguments)
	a.EmitCritical(Message{Source: SourceAgent, Type: MessageTypeToolCallRequest, Payload: ToolCallEvent{
		Name: call.Name, Arguments: safeArgsView, Risk: string(t.Risk(call.Arguments)),
	}})
	a.audit(ctx, audit.ActionToolCallRequest, map[string]any{"name": call.Name, "contract_version": tools.CatalogVersion, "tool_call_id": call.ID, "arguments": safeArgsView})
	if err := a.scopeCheck(ctx, call); err != nil {
		if call.Name == "get_secret_value" {
			a.flowNotice(ctx, sse.NoticeWarning, "SECRET_ACCESS_DENIED", "你没有权限读取该 namespace 下的 Secret，请联系管理员授权。")
		}
		a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
			"name": call.Name, "reason": "scope_denied", "detail": err.Error(),
		})
		return tools.ExecutionError(err)
	}
	if preparer, ok := t.(tools.ExecutionContextPreparer); ok {
		var err error
		actor := a.TurnUserID
		if actor == "" {
			actor = a.Session.UserID
		}
		ctx, err = preparer.PrepareExecutionContext(ctx, call.Arguments, actor, a.Session.ID)
		if err != nil {
			return tools.ExecutionError(err)
		}
	}
	var validateVersion func(context.Context) error
	if a.AccessScope != nil && a.AccessScope.Policy != nil {
		if guard, ok := t.(interface {
			PrepareExecution(context.Context, json.RawMessage, *tools.AccessScope) (func(context.Context) error, error)
		}); ok {
			var guardErr error
			validateVersion, guardErr = guard.PrepareExecution(ctx, call.Arguments, a.AccessScope)
			if guardErr != nil {
				return tools.ResultError(guardErr.Error())
			}
		}
	}
	clusterAccessChecked := false
	if checker, ok := t.(tools.ClusterAccessChecker); ok && !t.IsReadOnly(call.Arguments) {
		if err := checker.CheckClusterAccess(ctx, call.Arguments); err != nil {
			a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
				"name": call.Name, "reason": "cluster_rbac_preflight", "detail": err.Error(),
			})
			return tools.ResultErrorWithCode(tools.ErrorRBACDenied, err.Error())
		}
		clusterAccessChecked = true
	}

	detail := a.approvalDecisionDetail(ctx, t, call.Arguments)
	if platform, ok := t.(tools.PlatformExecutionTool); ok && platform.PlatformExecution() {
		if a.redactSensitive(string(call.Arguments)) != string(call.Arguments) {
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "敏感值不能进入普通执行参数，请使用受控凭据通道")
		}
		detail = approvalDetail{decision: approval.DecisionAuto, matchReason: "platform_execution_ledger"}
	}
	decision := detail.decision
	mode := approval.ModeStrict
	if a.ApprovalPolicy != nil {
		mode = a.ApprovalPolicy.Mode
	}
	decisionAudit := map[string]any{
		"name":          call.Name,
		"approval_mode": mode,
		"risk":          t.Risk(call.Arguments),
		"readonly":      t.IsReadOnly(call.Arguments),
		"shell":         a.toolHasShell(t, call.Arguments),
		"decision":      decision,
		"match_reason":  detail.matchReason,
	}
	if detail.grant != nil {
		decisionAudit["grant_id"] = detail.grant.ID
	}
	if detail.guard != nil && len(detail.guard.Codes) > 0 {
		decisionAudit["guard_verdict"] = detail.guard.Verdict
		decisionAudit["guard_codes"] = detail.guard.Codes
	}
	a.audit(ctx, audit.ActionApprovalDecision, decisionAudit)
	if decision == approval.DecisionDeny {
		if detail.guard != nil {
			// Code Guard 拒绝：门禁原因原样回传模型，让它改方案而不是换个写法重试。
			a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
				"name": call.Name, "reason": "code_guard", "codes": detail.guard.Codes,
			})
			// 门禁码一并回传：模型只能靠稳定代码判断该改哪一条，中文原因给人看。
			return tools.ResultError("CODE_GUARD 拒绝（不可通过审批放行）[" +
				strings.Join(detail.guard.Codes, ",") + "]：" + strings.Join(detail.guard.Reasons, "；"))
		}
		return tools.ResultError("tool call denied by approval policy")
	}
	humanConfirmed := false
	if decision == approval.DecisionRequireApproval {
		secretRead := call.Name == "get_secret_value"
		mandatoryHuman := secretRead || a.toolHasShell(t, call.Arguments)
		if mandatory, ok := t.(tools.MandatoryHumanApproval); ok {
			mandatoryHuman = mandatoryHuman || mandatory.RequiresHumanApproval(call.Arguments)
		}
		if prepared, ok := t.(tools.PreparedHumanApproval); ok && prepared.RequiresHumanApprovalPrepared(ctx, call.Arguments) {
			mandatoryHuman = true
		}
		if a.Approver == nil {
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "APPROVER_UNAVAILABLE: 此操作需要真人确认，当前没有可用的确认通道")
		}
		if mandatoryHuman {
			batchApproved = false
		}
		key := declineKey(call.Name, safeCallArgs)
		// 先查拒绝计数 ≥ 上限？是 → 不再打扰用户，直接返回"硬拦截 + 替代方案提示"，LLM 必须收敛到新方案。
		if a.Session.Declined(key) >= maxDeclinesBeforeBlock {
			a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
				"name": call.Name, "reason": "declined twice, blocked (no user prompt)",
			})
			return tools.ResultError(a.formatBlockedDeclineMsg(call.Name, key))
		}
		if batchApproved {
			// 批量审批已预授权，跳过个体审批。
			a.audit(ctx, audit.ActionApprovalSkipped, map[string]any{"name": call.Name, "batch": true})
		} else if mandatoryHuman || !a.Session.Approved(key) {
			a.audit(ctx, audit.ActionApprovalRequested, map[string]any{"name": call.Name, "risk": t.Risk(call.Arguments)})
			prompt := fmt.Sprintf("将执行以下操作（风险等级：%s）：", t.Risk(call.Arguments))
			if d, ok := t.(tools.CommandDescriber); ok {
				if cmd, change := d.Describe(call.Arguments); cmd != "" {
					prompt += "\n\n命令：\n" + a.redactSensitive(cmd)
					if change != "" {
						prompt += "\n\n变更：\n" + a.redactSensitive(change)
					}
				}
			} else {
				prompt += "\n\n工具：" + call.Name + "\n参数：" + string(safeCallArgs)
			}
			prompt += "\n\n是否执行？"
			plan := a.approvalPlan(t, call, detail, clusterAccessChecked)
			if planner, ok := t.(tools.PreparedApprovalPlanner); ok {
				resolved := planner.PreparedApproval(ctx, call.Arguments)
				resolved.Tool = plan.Tool
				resolved.Risk = plan.Risk
				resolved.Target.Cluster = plan.Target.Cluster
				if len(resolved.Checks) == 0 {
					resolved.Checks = plan.Checks
				} else {
					for _, check := range plan.Checks {
						if check.Name != "集群 RBAC" {
							resolved.Checks = append(resolved.Checks, check)
						}
					}
				}
				plan = a.safeApprovalPlan(resolved)
			}
			// 统一 Interaction：审批卡与问题卡同源展示，答复只代表展示状态，
			// 写权限仍由原审批门禁决定。
			interaction := a.newApprovalInteraction(plan, call.ID)
			if record != nil {
				record.ApprovalID = interaction.InteractionID
			}
			// P1.8: 审批 Step（挂起到等待用户确认）。
			approvalStep := a.beginStep(ctx, session.StepApproval, call.Name, "")
			a.waitStep(ctx, approvalStep)
			approvalOptions := []UserChoiceOption{
				{Label: "是", Value: ChoiceYes},
				{Label: "是，本次会话不再询问", Value: ChoiceYesNoAskAgain},
				{Label: "否", Value: ChoiceNo},
			}
			if !mandatoryHuman && approval.GrantEligibleRisk(t.Risk(call.Arguments)) {
				approvalOptions = []UserChoiceOption{
					{Label: "确认执行", Value: ChoiceYes},
					{Label: "本次会话不再询问", Value: ChoiceYesNoAskAgain},
					{Label: "拒绝", Value: ChoiceNo},
				}
			} else {
				approvalOptions = []UserChoiceOption{
					{Label: "确认执行", Value: ChoiceYes},
					{Label: "拒绝", Value: ChoiceNo},
				}
			}
			for _, option := range approvalOptions {
				interaction.Options = append(interaction.Options, sse.ChoiceOption{Label: option.Label, Value: option.Value})
			}
			a.flowInteraction(ctx, interaction)
			approvalStarted := time.Now()
			choice, err := a.confirmApproval(ctx, prompt, approvalOptions, plan, call.ID, interaction.InteractionID)
			a.turn.Approvals++
			a.turn.ApprovalWaitMs += time.Since(approvalStarted).Milliseconds()
			if mandatoryHuman && choice != ChoiceYes && choice != ChoiceNo && err == nil {
				choice = ChoiceNo
			}
			// 审批返回后（无论结果）本轮继续运行，等待态必须显式结束。
			a.flowTurnStatus(ctx, sse.TurnRunning, "", sse.ActivityExecuting, "")
			if err != nil {
				interaction.Status = sse.InteractionCanceled
				a.flowInteraction(ctx, interaction)
				a.audit(ctx, audit.ActionApprovalDenied, map[string]any{"name": call.Name, "reason": err.Error()})
				a.completeStep(ctx, approvalStep, false, err.Error())
				// 放弃的审批同样留下合成结果（D7）：明确命令没有执行，也没有排队。
				return tools.ResultErrorWithCode(tools.ErrorPolicyDenied,
					"审批未完成（超时、取消或确认通道不可用）：命令未被执行，也未提交或排队审批。需要执行请重新发起确认，或改用只读方案继续调查。")
			}
			if choice == ChoiceNo {
				interaction.Status = sse.InteractionRejected
			} else {
				interaction.Status = sse.InteractionApproved
			}
			interaction.Answer = choice
			a.flowInteraction(ctx, interaction)
			switch choice {
			case ChoiceYesNoAskAgain:
				a.completeStep(ctx, approvalStep, true, "approved_forever")
				a.Session.AddApproved(key)
				grantAudit := map[string]any{"name": call.Name, "choice": choice}
				if g, ok := approval.NewGrant(a.grantRequestFor(t, call.Arguments)); ok {
					a.Session.AddGrant(g)
					grantAudit["grant_id"] = g.ID
					grantAudit["operation"] = g.Operation
					grantAudit["kind"] = g.Kind
					grantAudit["name"] = g.Name
					grantAudit["namespace"] = g.Namespace
				}
				a.audit(ctx, audit.ActionApprovalGranted, grantAudit)
			case ChoiceYes:
				humanConfirmed = true
				a.completeStep(ctx, approvalStep, true, "approved")
				a.audit(ctx, audit.ActionApprovalGranted, map[string]any{"name": call.Name, "choice": choice})
			default:
				a.completeStep(ctx, approvalStep, false, "declined")
				total := a.Session.AddDeclined(key)
				a.Session.RemoveGrantMatching(a.grantRequestFor(t, call.Arguments))
				a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
					"name": call.Name, "choice": choice, "declineCount": total,
				})
				return tools.ResultError(a.formatDeclinedMsg(call.Name, key, total))
			}
		} else {
			a.audit(ctx, audit.ActionApprovalSkipped, map[string]any{"name": call.Name})
		}
	}
	// 审批通过后才索取 Secret 明文值（三期 R4.5）：值只活在 execCtx 里，不进历史。
	execCtx, secretErr := a.collectSecretValues(ctx, t, call.ID, call.Arguments)
	if secretErr != "" {
		return tools.ResultError(secretErr)
	}
	if err := a.scopeCheck(execCtx, call); err != nil {
		a.audit(ctx, audit.ActionApprovalDenied, map[string]any{"name": call.Name, "reason": "scope_revoked"})
		return tools.ResultErrorWithCode(tools.ErrorScopeDenied, err.Error())
	}
	if validateVersion != nil {
		if err := validateVersion(execCtx); err != nil {
			return tools.ResultError(err.Error())
		}
	}
	if preparer, ok := t.(tools.ExecutionContextPreparer); ok {
		preparedAuto := false
		if pa, ok := t.(tools.PreparedAutoApproval); ok {
			preparedAuto = pa.AllowsPreparedAuto(execCtx, call.Arguments)
		}
		requiresHuman := false
		if mandatory, ok := t.(tools.MandatoryHumanApproval); ok && !preparedAuto {
			requiresHuman = mandatory.RequiresHumanApproval(call.Arguments)
		}
		if !preparedAuto {
			if prepared, ok := t.(tools.PreparedHumanApproval); ok && prepared.RequiresHumanApprovalPrepared(execCtx, call.Arguments) {
				requiresHuman = true
			}
		}
		if requiresHuman && !humanConfirmed {
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "APPROVER_UNAVAILABLE: current call requires explicit human confirmation")
		}
		var err error
		execCtx, err = preparer.AuthorizeExecutionContext(execCtx, call.Arguments)
		if err != nil {
			return tools.ExecutionError(err)
		}
	}
	if provider, ok := t.(tools.CapabilityProvider); ok && provider.Capability().Domain == "external_mcp" {
		var arguments any
		if err := json.Unmarshal(call.Arguments, &arguments); err == nil &&
			!reflect.DeepEqual(arguments, a.redactValue(arguments)) {
			return tools.ResultError("sensitive arguments cannot be sent to an external MCP server")
		}
	}
	a.flowTurnStatus(ctx, sse.TurnRunning, "", sse.ActivityExecuting, "")
	_, _, _, preparedPod := executor.PreparedPodExecBinding(execCtx, a.Session.UserID, a.Session.ID)
	_, preparedScale := executor.PreparedDeploymentScale(execCtx, a.Session.Cluster)
	if preparedPod || preparedScale {
		if flow, ok := a.Flow.(interface {
			BeginToolDispatch(context.Context, string) error
		}); ok {
			if err := flow.BeginToolDispatch(execCtx, call.ID); err != nil {
				return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "执行记录无法确认，命令未派发")
			}
		}
	}
	executionStarted = true
	// 工具调用的稳定身份来自 Loop：同一次调用（含网络重试/恢复）复用同一
	// toolCallID，用户的主动复查是一次新的调用，必须得到新的观测身份。
	execCtx = tools.WithToolCallID(execCtx, call.ID)
	tr, err := t.Execute(execCtx, call.Arguments)
	if err != nil {
		tr = tools.ResultError(err.Error())
	}
	if tr.Deferred != nil {
		return tr
	}
	presentation := tools.Present(tr)
	outcomeUnknown := false
	if !presentation.Ok && (!t.IsReadOnly(call.Arguments) || a.toolHasShell(t, call.Arguments)) {
		code := presentation.ErrorCode
		if code == tools.ErrorTimeout || code == tools.ErrorClusterUnavailable || code == tools.ErrorToolFailed || code == tools.ErrorSubmissionUnknown {
			a.unknownWrite = true
			outcomeUnknown = true
		}
	}
	a.recordSensitiveValues(tr.SensitiveValues)
	hasErr := !presentation.Ok
	responseAudit := map[string]any{
		// readonly/risk 让四期审计能把非只读工具响应归类为 RESOURCE_MUTATION（P1.11）。
		"name": call.Name, "contract_version": tools.CatalogVersion, "tool_call_id": call.ID, "result_status": presentation.Status, "truncated": tr.Truncated, "error": hasErr,
		"readonly": t.IsReadOnly(call.Arguments), "risk": string(t.Risk(call.Arguments)),
	}
	if outcomeUnknown {
		responseAudit["status"] = "unknown"
	}
	if result, ok := tr.Data.(executor.Result); ok && result.ExecutionLocation == "pod" {
		responseAudit["execution_location"] = result.ExecutionLocation
		responseAudit["diagnostic_rule"] = result.DiagnosticRule
		responseAudit["plan_fingerprint"] = result.PlanFingerprint
		responseAudit["duration_ms"] = result.DurationMs
		responseAudit["exit_code"] = result.ExitCode
		responseAudit["timed_out"] = result.TimedOut
		responseAudit["remote_termination_confirmed"] = result.RemoteTerminationConfirmed
		responseAudit["target"] = result.PodTarget
		responseAudit["cluster_id"] = a.Session.Cluster

	}
	a.audit(ctx, audit.ActionToolCallResponse, responseAudit)
	if touches := tools.SecretTouchesFromData(tr.Data); len(touches) > 0 {
		// 三期 R4.6：审计只记 key/长度/SHA-256/来源，明文值从不落盘。
		a.audit(ctx, audit.ActionSecretTouched, map[string]any{
			"name": call.Name, "mark": "SECRET_TOUCHED", "secrets": touches,
		})
	}
	return tr
}

func (a *Agent) confirmApproval(ctx context.Context, prompt string, options []UserChoiceOption, plan tools.ApprovalPlan, toolCallID, interactionID string) (string, error) {
	// 等待审批是运行状态的一部分，与“连接状态”分离由前端独立展示。
	a.flowTurnStatus(ctx, sse.TurnWaiting, sse.WaitApproval, "", "")
	if structured, ok := a.Approver.(StructuredApprover); ok {
		return structured.ConfirmStructured(ctx, ApprovalRequest{
			Prompt: prompt, Options: options, Plan: plan,
			ToolCallID: toolCallID, InteractionID: interactionID,
		})
	}
	return a.Approver.Confirm(ctx, prompt, options)
}

func (a *Agent) approvalPlan(t tools.Tool, call llm.ToolCall, detail approvalDetail, clusterAccessChecked bool) tools.ApprovalPlan {
	plan := tools.ApprovalPlan{
		Tool:      t.Name(),
		Risk:      string(t.Risk(call.Arguments)),
		Operation: t.Name(),
		Summary:   string(call.Arguments),
	}
	if planner, ok := t.(tools.ApprovalPlanner); ok {
		plan = planner.PreviewApproval(call.Arguments)
		plan.Tool = t.Name()
		plan.Risk = string(t.Risk(call.Arguments))
	} else if describer, ok := t.(tools.CommandDescriber); ok {
		if command, change := describer.Describe(call.Arguments); command != "" {
			plan.Command = command
			plan.Summary = change
		}
	}
	if plan.Title == "" {
		plan.Title = "需要审批的 Kubernetes 操作"
	}
	if plan.Target.Cluster == "" && a.Session != nil {
		plan.Target.Cluster = a.Session.Cluster
	}
	plan.Checks = append(plan.Checks, tools.ApprovalCheck{
		Name: "平台授权", Status: "passed", Message: "当前用户允许发起该操作，仍需人工确认",
	})
	if a.AccessScope != nil && a.AccessScope.RequestEnforced {
		if provider, ok := t.(tools.CapabilityProvider); ok && provider.Capability().Command {
			plan.Checks[len(plan.Checks)-1].Status = "unknown"
			plan.Checks[len(plan.Checks)-1].Message = "运行绑定已建立；实际资源请求在执行时由统一 Authorizer 判定"
		}
	}
	if clusterAccessChecked {
		plan.Checks = append(plan.Checks, tools.ApprovalCheck{
			Name: "集群 RBAC", Status: "passed", Message: "当前执行身份已通过 Kubernetes 权限预检",
		})
	} else {
		plan.Checks = append(plan.Checks, tools.ApprovalCheck{
			Name: "集群 RBAC", Status: "unknown", Message: "本次操作未获得可用性预检结果，执行时仍会校验",
		})
	}
	if detail.guard != nil {
		status := "passed"
		if detail.guard.Denied() {
			status = "denied"
		}
		plan.Checks = append(plan.Checks, tools.ApprovalCheck{
			Name: "Code Guard", Status: status, Message: strings.Join(detail.guard.Reasons, "；"),
		})
	}
	return a.safeApprovalPlan(plan)
}

func (a *Agent) scopeCheck(ctx context.Context, call llm.ToolCall) error {
	if a.AccessScope == nil {
		return nil
	}
	scope := a.AccessScope
	if scope.Refresh != nil {
		fresh, err := scope.Refresh(ctx)
		if err != nil || fresh == nil {
			return fmt.Errorf("SCOPE_DENIED: 当前授权已失效")
		}
		scope = fresh
	}
	checked := *scope
	checked.ResolveResource = a.AccessScope.ResolveResource
	checked.RequestContext = ctx
	checked.RequestEnforced = a.AccessScope.RequestEnforced
	if checked.Policy != nil {
		return a.Tools.Authorize(checked, call.Name, call.Arguments)
	}
	return a.Tools.AuthorizeLegacy(checked, call.Name, call.Arguments)
}

// collectSecretValues 在审批通过后、工具执行前逐个索取 $ASK 的 Secret 明文值（三期 R4.5）。
//
// 这是 Secret 值进入执行器的唯一入口：值只存在于返回的 ctx 里，随本次工具调用结束消失，
// 不进会话文件、审计、LLM 请求，也不缓存进 Session。交互通道不具备安全取值能力时直接拒绝，
// 宁可让模型改用 $GENERATE，也不让明文值绕道进入对话历史。
func (a *Agent) collectSecretValues(ctx context.Context, t tools.Tool, toolCallID string, input json.RawMessage) (context.Context, string) {
	planner, ok := t.(tools.SecretValuePlanner)
	if !ok {
		return ctx, ""
	}
	pending, ok := planner.PendingSecretValues(input)
	if !ok || len(pending) == 0 {
		return ctx, ""
	}
	approver, ok := a.Approver.(SecretValueApprover)
	if !ok {
		return ctx, "该创建含需要用户提供的 Secret 值，但当前运行方式无法安全取值（非交互/无人审批通道）。请改用 $GENERATE 由执行器生成随机值，或在交互式 CLI/Web 会话中重试"
	}
	values := make(map[tools.SecretValueKey]string, len(pending))
	for _, item := range pending {
		a.audit(ctx, audit.ActionSecretValueRequested, map[string]any{"tool": t.Name(), "key": item.Key})
		interaction := &sse.Interaction{
			InteractionID: "int_" + newID(), TurnID: a.turn.ID, ToolCallID: toolCallID,
			Kind: sse.InteractionSecretRead, Status: sse.InteractionPending,
			Prompt: a.redactSensitive(item.Prompt), Secret: true,
		}
		a.flowInteraction(ctx, interaction)
		a.flowTurnStatus(ctx, sse.TurnWaiting, sse.WaitSecret, "", "")
		value, err := approver.RequestSecretValue(ctx, SecretValueRequest{
			Prompt: item.Prompt, InteractionID: interaction.InteractionID, ToolCallID: toolCallID,
		})
		a.flowTurnStatus(ctx, sse.TurnRunning, "", sse.ActivityExecuting, "")
		if err != nil {
			interaction.Status = sse.InteractionCanceled
			a.flowInteraction(ctx, interaction)
			return ctx, "Secret 取值失败：" + err.Error()
		}
		if strings.TrimSpace(value) == "" {
			interaction.Status = sse.InteractionRejected
			a.flowInteraction(ctx, interaction)
			a.audit(ctx, audit.ActionApprovalDenied, map[string]any{
				"tool": t.Name(), "key": item.Key, "reason": "secret_value_not_provided",
			})
			return ctx, "USER_DECLINED_SECRET_VALUE: 用户未提供 " + item.Key.String() +
				" 的值，本次创建已取消。不要重复追问同一个值；可改用 $GENERATE 生成随机值，或与用户确认下一步方案"
		}
		interaction.Status = sse.InteractionAnswered
		a.flowInteraction(ctx, interaction)
		values[item.Key] = value
	}
	return tools.WithSecretValues(ctx, values), ""
}

// declinedResult 判断工具结果是否属于“用户拒绝/未提供”而不是执行失败。
func (a *Agent) declinedResult(text string) bool {
	for _, marker := range []string{"USER_EXPLICITLY_DECLINED", "DECLINED_TOO_MANY_TIMES", "USER_DECLINED_SECRET_VALUE"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// formatDeclinedMsg 格式化第一次/第二次"被用户拒绝"时回传给 LLM 的文本。
// 第一次提示"换低风险替代方案"，第二次到达阈值前提示"再提同一个写操作将被自动拦截"。
func (a *Agent) formatDeclinedMsg(toolName, key string, declineCount int) string {
	base := fmt.Sprintf("USER_EXPLICITLY_DECLINED: 用户否决了写操作 %s。这不是工具错误，也不是需要重试的临时故障，而是用户明确表示不同意该变更。\n下一步必须：① 不要再用相同或等效的写参数重试；② 给出至少一个更低风险/更小范围的替代性修复方案供用户选择；③ 若涉及多选参数（如 StorageClass 选项、命名空间、副本数），必须先向用户澄清再行动。", toolName)
	if declineCount >= maxDeclinesBeforeBlock-1 {
		base += fmt.Sprintf("\n\n提醒：这是该操作在本会话第 %d 次被拒绝，再提同一写操作将被系统自动拦截并强制要求换方案。", declineCount)
	}
	return base
}

// formatBlockedDeclineMsg 格式化"被拒 ≥2 次"后的硬拦截消息，明确告知 LLM 必须换方案。
func (a *Agent) formatBlockedDeclineMsg(toolName, key string) string {
	return fmt.Sprintf(
		"DECLINED_TOO_MANY_TIMES: 用户已在本会话 %d 次否决写操作 %s，系统自动拦截。\n必须：(1) 停止使用相同或等效的破坏性写参数；(2) 选择更小范围的等价替代方案（如 Patch 替代 Delete、标注替代删除、保留数据）；(3) 如果是 PVC 绑定失败类场景，优先 kubectl patch pvc 或 kubectl patch storageclass，绝不允许 kubectl delete pvc 当作首选；(4) 换方案前先向用户复述：\"我之前的 X 方案被你否决了，现改用 Y 更小范围方案，是否接受？\"。",
		maxDeclinesBeforeBlock, toolName,
	)
}

func addUsage(a, b llm.TokenUsage) llm.TokenUsage {
	return llm.TokenUsage{
		PromptTokens:     a.PromptTokens + b.PromptTokens,
		CompletionTokens: a.CompletionTokens + b.CompletionTokens,
		TotalTokens:      a.TotalTokens + b.TotalTokens,
		CachedTokens:     a.CachedTokens + b.CachedTokens,
		ReasoningTokens:  a.ReasoningTokens + b.ReasoningTokens,
	}
}
