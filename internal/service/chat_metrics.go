package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// ChatMetrics 是生产指标看板的聚合口径（V4 P3 D8）。全部来自已落库的
// Turn 事实，不做采样外推；窗口内无终态回合时比率为 0。
type ChatMetrics struct {
	Since time.Time `json:"since"`
	Turns int       `json:"turns"`
	// ZeroDeliveryRate 零交付率：终态回合中最终答案为空的比例。
	ZeroDeliveryRate float64 `json:"zeroDeliveryRate"`
	// BoundaryShare boundary 占比：终态回合中出现过边界类工具失败的比例。
	BoundaryShare float64 `json:"boundaryShare"`
	// AvgToolCalls 平均工具调用数（按终态回合）。
	AvgToolCalls float64 `json:"avgToolCalls"`
	// SynonymRetryRate 同义重试率：被同参拦截的重试 / 工具调用总数。
	SynonymRetryRate float64 `json:"synonymRetryRate"`
	// ApprovalWaitAvgMs 审批平均等待毫秒（按审批次数）。
	ApprovalWaitAvgMs float64 `json:"approvalWaitAvgMs"`
	// TruncationRate 截断率：被截断的工具结果 / 工具调用总数。
	TruncationRate float64 `json:"truncationRate"`
	// ContinueShare 用户「继续」占比：输入为续跑指令的回合比例。
	ContinueShare float64 `json:"continueShare"`
}

// ChatMetricsProvider 是 ChatService 的可选指标面：装配处按类型断言获取，
// 不改动 ChatService 接口本身（测试 fake 不受影响）。
type ChatMetricsProvider interface {
	ChatMetrics(ctx context.Context, window time.Duration) (*ChatMetrics, error)
}

// recentTurnLister 是 turnStore 的可选查询面（避免改动 TurnStore 接口）。
type recentTurnLister interface {
	ListRecent(ctx context.Context, since time.Time, limit int) ([]*session.Turn, error)
}

// ChatMetrics 聚合最近 window 时间窗内的回合指标。window 缺省 24h，上限 30 天。
func (s *chatService) ChatMetrics(ctx context.Context, window time.Duration) (*ChatMetrics, error) {
	if s.store == nil {
		return nil, fmt.Errorf("chat metrics requires platform store")
	}
	lister, ok := s.store.Turns().(recentTurnLister)
	if !ok {
		return nil, fmt.Errorf("chat metrics unsupported by current store")
	}
	if window <= 0 {
		window = 24 * time.Hour
	}
	if window > 30*24*time.Hour {
		window = 30 * 24 * time.Hour
	}
	since := time.Now().Add(-window)
	turns, err := lister.ListRecent(ctx, since, 5000)
	if err != nil {
		return nil, err
	}
	m := &ChatMetrics{Since: since, Turns: len(turns)}
	var terminal, zeroDelivery, boundary, continueTurns int
	var toolCalls, synonymRetries, truncated, approvals int
	var approvalWaitMs int64
	for _, t := range turns {
		if isContinueInput(t.Input) {
			continueTurns++
		}
		switch t.Status {
		case session.TurnDone, session.TurnFailed, session.TurnCanceled:
			terminal++
		default:
			continue
		}
		if strings.TrimSpace(t.Output) == "" {
			zeroDelivery++
		}
		if hasBoundaryFailure(t.FailureCounts) {
			boundary++
		}
		toolCalls += t.ToolCalls
		synonymRetries += t.SynonymRetries
		truncated += t.TruncatedTools
		approvals += t.Approvals
		approvalWaitMs += t.ApprovalWaitMs
	}
	rate := func(n, d int) float64 {
		if d == 0 {
			return 0
		}
		return float64(n) / float64(d)
	}
	m.ZeroDeliveryRate = rate(zeroDelivery, terminal)
	m.BoundaryShare = rate(boundary, terminal)
	m.AvgToolCalls = rate(toolCalls, terminal)
	m.SynonymRetryRate = rate(synonymRetries, toolCalls)
	m.TruncationRate = rate(truncated, toolCalls)
	m.ContinueShare = rate(continueTurns, len(turns))
	if approvals > 0 {
		m.ApprovalWaitAvgMs = float64(approvalWaitMs) / float64(approvals)
	}
	return m, nil
}

// hasBoundaryFailure 复用工具四态分类：任一失败码属 boundary 即计入。
func hasBoundaryFailure(counts map[string]int) bool {
	for code, n := range counts {
		if n > 0 && tools.ResultClass(tools.ToolPresentation{ErrorCode: code}) == tools.ResultClassBoundary {
			return true
		}
	}
	return false
}

// isContinueInput 判断用户输入是否为续跑指令（「继续」类短语，非完整问题）。
func isContinueInput(input string) bool {
	q := strings.ToLower(strings.TrimSpace(input))
	switch q {
	case "继续", "继续吧", "接着", "接着说", "继续执行", "go on", "continue", "keep going":
		return true
	}
	return false
}