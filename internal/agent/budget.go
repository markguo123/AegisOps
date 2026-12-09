// Output budgeting and the turn delivery contract are adapted from HolmesGPT
// commit 0e55d511c (Apache-2.0): holmes/core/llm.py:391-400,
// holmes/core/tool_calling_llm.py:246-256 and
// holmes/core/tools_utils/tool_context_window_limiter.py:69,97-139.
package agent

import (
	"fmt"
	"strings"
)

// 回合终态原因码：稳定、可导出，不随文案变化。
const (
	TerminalReasonEmptyResponse = "EMPTY_RESPONSE"
	TerminalReasonMaxToolCalls  = "MAX_TOOL_CALLS"
	TerminalReasonMaxIterations = "MAX_ITERATIONS"
	TerminalReasonTimeout       = "TURN_TIMEOUT"
	TerminalReasonModelFailed   = "MODEL_REQUEST_FAILED"
	TerminalReasonContextBudget = "CONTEXT_BUDGET"
)

// OutputBudget 是每次模型请求显式下发的输出预留：
// max(64000, 窗口×12%)，再按模型真实最大输出封顶。
// modelMaxOutput<=0 表示提供方未声明上限，此时不封顶。
func OutputBudget(contextWindow, modelMaxOutput int) int {
	budget := max(64000, contextWindow*12/100)
	if modelMaxOutput > 0 {
		return min(budget, modelMaxOutput)
	}
	// 提供方未声明真实上限时，预留不得超过窗口一半，否则输入没有空间。
	if contextWindow > 0 {
		return min(budget, max(1024, contextWindow/2))
	}
	return budget
}

// ResultTokenLimit 是单条工具结果进入模型上下文的 token 限额：
// min(窗口×15%, 25000)。超限结果落盘并只回预览。
func ResultTokenLimit(contextWindow int) int {
	if contextWindow <= 0 {
		return 25000
	}
	return min(contextWindow*15/100, 25000)
}

// emptyAnswerMessage 把「无 tool_call 且 content 为空」翻译成面向用户的终态文案。
// 拒答类 finish_reason 与其他结束原因分开说明，原文案不暴露网关异常。
func emptyAnswerMessage(finishReason string) string {
	switch finishReason {
	case "content_filter", "refusal":
		return fmt.Sprintf("模型拒绝回答本次请求（finish_reason: %s），请改写请求或更换模型。", finishReason)
	default:
		if finishReason == "" {
			finishReason = "unknown"
		}
		return fmt.Sprintf("模型结束本轮但未给出答案（finish_reason: %s），请重试。", finishReason)
	}
}

// budgetClosingMessage 是收口轮仍无文本时的兜底结论：说明预算事实与已执行规模，
// 指引用户缩小范围，而不是返回空答案或英文异常。
func budgetClosingMessage(reason string, toolCalls int) string {
	label := map[string]string{
		TerminalReasonMaxToolCalls:  "工具调用次数上限",
		TerminalReasonMaxIterations: "模型迭代轮次上限",
		TerminalReasonTimeout:       "本轮执行时间预算",
	}[reason]
	if label == "" {
		label = "执行预算"
	}
	return fmt.Sprintf("本轮调查已触及%s（%s），已执行 %d 次工具调用，模型未在收口轮给出结论。"+
		"上方工具结果保留了已收集的证据；请缩小问题范围或就具体资源分步追问。", label, reason, toolCalls)
}

// toolCallMarkupOnly 识别「伪装成文本的工具调用标记」（如 DeepSeek 私有部署的 DSML）。
// 收口轮移除 tools 后部分模型会把调用标记写进正文；这不是用户可读结论，
// 必须按无文本处理走兜底，不得原样交付（真机验收 2026-12-09 发现）。
func toolCallMarkupOnly(text string) bool {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "<") {
		return false
	}
	return strings.Contains(t, "invoke") &&
		(strings.Contains(t, "DSML") || strings.Contains(t, "function_calls"))
}