package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

// modelFailureMessage 把模型/网关失败翻译成面向用户的中文终态文案。
// 稳定 reason code 随文案给出，网关原文只进日志与审计（D1 超时收口同口径）。
func modelFailureMessage(err error) string {
	var apiErr *llm.APIError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "模型请求超时（TURN_TIMEOUT），本轮已停止生成；请重试或缩小问题范围。"
	case errors.As(err, &apiErr):
		switch {
		case apiErr.StatusCode == 429:
			return "模型网关限流（RATE_LIMITED），请稍后重试。"
		case apiErr.StatusCode == 401 || apiErr.StatusCode == 403:
			return fmt.Sprintf("模型网关拒绝了当前凭据（AUTHENTICATION_EXPIRED，HTTP %d），请检查模型配置。", apiErr.StatusCode)
		case apiErr.StatusCode >= 500:
			return fmt.Sprintf("模型网关暂时不可用（CLUSTER_UNAVAILABLE，HTTP %d），请稍后重试。", apiErr.StatusCode)
		default:
			return fmt.Sprintf("模型网关拒绝了本次请求（MODEL_REQUEST_FAILED，HTTP %d），详细原因已记录到审计日志。", apiErr.StatusCode)
		}
	default:
		return "模型请求失败（MODEL_REQUEST_FAILED），请稍后重试；详细原因已记录到审计日志。"
	}
}

// deliverFinal 交付本轮终态：写回模型历史、提交最终消息与 Turn 终态。
// 所有退出路径（正常回答、空响应固定文案、预算收口）共用这一条交付通道，
// 保证「每轮都有可读结论」且终态原因码可导出。
func (a *Agent) deliverFinal(ctx context.Context, reason *session.Step, answer string, usage llm.TokenUsage, finishReason, terminalReason string, toolCalls int, failed bool) (string, llm.TokenUsage, error) {
	answer = a.redactSensitive(answer)
	a.turn.FinishReason = finishReason
	a.turn.TerminalReason = terminalReason
	a.turn.ToolCalls = toolCalls
	a.turn.Token = toSessionUsage(usage)
	a.Session.AddMessage(session.Message{Role: "assistant", Type: "text", Content: answer})
	if reason != nil {
		a.completeStep(ctx, reason, !failed, truncateText(answer, 240))
	}
	a.flowFinalMessageID = a.flowMsgID()
	a.completeFlowMessage(ctx, sse.PurposeFinal, answer, nil)
	response := a.beginStep(ctx, session.StepResponse, "", "")
	a.completeStep(ctx, response, !failed, truncateText(answer, 240))
	if failed {
		a.turn.Output = answer
		_ = a.turn.Fail(answer)
	} else {
		_ = a.turn.Complete(answer)
	}
	return answer, usage, nil
}

// closeTurn 是预算耗尽后的收口轮：用独立 context（不受软预算到期影响）
// 发一次 tools=None 请求，强制模型基于已收集证据给出文本结论。
// 模型仍无文本时交付兜底中文结论，绝不返回空答案。
func (a *Agent) closeTurn(ctx context.Context, msgs []llm.Message, usage llm.TokenUsage, toolCalls int, reason string, meter contextMeter) (string, llm.TokenUsage, error) {
	window := a.ClosingWindow
	if window <= 0 {
		window = 60 * time.Second
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), window)
	defer cancel()

	a.flowTurnStatus(closeCtx, sse.TurnRunning, "", sse.ActivityGenerating, "")
	step := a.beginStep(closeCtx, session.StepReason, "", "")
	req := llm.ChatRequest{Messages: msgs, MaxTokens: a.OutputTokens}
	remaining := 4
	prepared, compactUsage, err := a.prepareContext(closeCtx, msgs, nil, a.turn.Input, &remaining, meter)
	usage = addUsage(usage, compactUsage)
	if err == nil {
		req.Messages = prepared
	}
	// 收口轮同样是模型调用，必须走同一套日 token 预算：预留失败即交付中性
	// 额度说明并终止，不再发起请求（避免收口轮本身超支）。
	if reserveErr := a.usageTurn.Reserve(EstimateRequestTokens(req.Messages, nil) + req.MaxTokens); reserveErr != nil {
		a.audit(closeCtx, "usage_limit", map[string]any{"reason": reason, "code": usageLimitCode(reserveErr)})
		a.flowNotice(closeCtx, sse.NoticeWarning, usageLimitCode(reserveErr), reserveErr.Error())
		return a.deliverFinal(closeCtx, step, reserveErr.Error(), usage, "", TerminalReasonUsageLimit, toolCalls, false)
	}
	a.beginFlowMessage(closeCtx)
	resp, _, chatErr := a.chatOnce(closeCtx, "native", req)
	// 与主循环同口径：立即按真实用量结算，释放未使用的预留。
	actualTokens := 0
	if resp != nil {
		actualTokens = resp.Usage.TotalTokens
	}
	a.usageTurn.Settle(actualTokens)
	var limitErr *UsageLimitError
	if errors.As(chatErr, &limitErr) {
		return a.deliverFinal(closeCtx, step, limitErr.Error(), usage, "", TerminalReasonUsageLimit, toolCalls, false)
	}
	finishReason := ""
	if resp != nil {
		usage = addUsage(usage, resp.Usage)
		finishReason = resp.FinishReason
	}
	answer := ""
	if resp != nil {
		answer = strings.TrimSpace(resp.Content)
	}
	if toolCallMarkupOnly(answer) {
		a.audit(closeCtx, "turn_closing_markup", map[string]any{"reason": reason})
		answer = ""
	}
	if answer == "" {
		if chatErr != nil {
			a.audit(closeCtx, "turn_closing_failed", map[string]any{"reason": reason, "error": chatErr.Error()})
		}
		answer = budgetClosingMessage(reason, toolCalls)
	}
	return a.deliverFinal(closeCtx, step, answer, usage, finishReason, reason, toolCalls, false)
}
