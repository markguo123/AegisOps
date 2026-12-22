package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestUsageGuardRateLimit(t *testing.T) {
	guard := NewUsageGuard(UsageLimits{RequestsPerMinute: 2})
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)
	guard.now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		turn, err := guard.BeginTurn("u1")
		if err != nil {
			t.Fatalf("第 %d 次应放行: %v", i+1, err)
		}
		turn.End()
	}
	_, err := guard.BeginTurn("u1")
	if err == nil || usageLimitCode(err) != UsageCodeRate {
		t.Fatalf("第三次应命中速率限制: %v", err)
	}
	if !strings.Contains(err.Error(), "USAGE_RATE_LIMIT") || !strings.Contains(err.Error(), "没有调用模型") {
		t.Fatalf("速率提示必须中性并说明未产生操作: %v", err)
	}
	// 其他用户不受影响。
	if turn, otherErr := guard.BeginTurn("u2"); otherErr != nil {
		t.Fatalf("速率限制不应跨用户: %v", otherErr)
	} else {
		turn.End()
	}

	now = now.Add(61 * time.Second)
	if turn, ok := guard.BeginTurn("u1"); ok != nil {
		t.Fatalf("滑动窗口过期后应恢复: %v", ok)
	} else {
		turn.End()
	}
}

func TestUsageGuardConcurrency(t *testing.T) {
	guard := NewUsageGuard(UsageLimits{ConcurrentTurns: 1})
	first, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = guard.BeginTurn("u1")
	if err == nil || usageLimitCode(err) != UsageCodeConcurrency {
		t.Fatalf("并发超限应被拒绝: %v", err)
	}
	first.End()
	first.End() // 幂等：重复结束不得把计数减成负数
	second, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatalf("回合结束后应恢复: %v", err)
	}
	second.End()
	if u := guard.users["u1"]; u.activeTurns != 0 {
		t.Fatalf("activeTurns = %d, want 0", u.activeTurns)
	}
}

func TestUsageGuardTokenBudgetReserveSettleAndDayRollover(t *testing.T) {
	guard := NewUsageGuard(UsageLimits{TokenBudgetPerDay: 100})
	now := time.Date(2026, 12, 21, 23, 0, 0, 0, time.Local)
	guard.now = func() time.Time { return now }

	turn, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := turn.Reserve(60); err != nil {
		t.Fatalf("预算内预留应成功: %v", err)
	}
	if err := turn.Reserve(50); err == nil || usageLimitCode(err) != UsageCodeTokenBudget {
		t.Fatalf("超出剩余预算的预留应失败: %v", err)
	}
	turn.Settle(30)
	if u := guard.users["u1"]; u.usedTokens != 30 || u.reservedTokens != 0 {
		t.Fatalf("结算后 used=%d reserved=%d, want 30/0", u.usedTokens, u.reservedTokens)
	}
	turn.End()

	next, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Reserve(70); err != nil {
		t.Fatalf("剩余 70 应可预留: %v", err)
	}
	next.Settle(70)
	next.End()
	if _, err := guard.BeginTurn("u1"); err == nil || usageLimitCode(err) != UsageCodeTokenBudget {
		t.Fatalf("日额度用尽应拒绝新回合: %v", err)
	}

	now = now.Add(2 * time.Hour) // 跨入次日 00:00 后
	reset, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatalf("自然日切换后应恢复: %v", err)
	}
	if err := reset.Reserve(100); err != nil {
		t.Fatalf("新自然日应重新拥有完整预算: %v", err)
	}
	reset.End()
}

// TestUsageGuardConcurrentReservationShared 锁住并发回合共享预留：两个回合
// 各自预检都通过、合计却超支的漏洞必须被堵住。
func TestUsageGuardConcurrentReservationShared(t *testing.T) {
	guard := NewUsageGuard(UsageLimits{TokenBudgetPerDay: 100})
	a, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := guard.BeginTurn("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Reserve(60); err != nil {
		t.Fatal(err)
	}
	if err := b.Reserve(60); err == nil {
		t.Fatal("合计超过日预算的第二个预留必须失败")
	}
	a.Settle(10)
	a.End()
	if err := b.Reserve(60); err != nil {
		t.Fatalf("首个回合结算释放预留后应可预留: %v", err)
	}
	b.Settle(60)
	b.End()
	if u := guard.users["u1"]; u.usedTokens != 70 || u.reservedTokens != 0 || u.activeTurns != 0 {
		t.Fatalf("最终 used=%d reserved=%d active=%d, want 70/0/0", u.usedTokens, u.reservedTokens, u.activeTurns)
	}
}

func TestUsageGuardZeroLimitsUnlimited(t *testing.T) {
	guard := NewUsageGuard(UsageLimits{})
	turn, err := guard.BeginTurn("u1")
	if err != nil || turn != nil {
		t.Fatalf("零额度应不限制: turn=%v err=%v", turn, err)
	}
	// nil 回合上的预留/结算必须安全（service 未装配额度时走同一路径）。
	turn.Reserve(1000)
	turn.Settle(1000)
	turn.End()
}

// TestUsageLimitDeliversNeutralBoundary 锁住额度用尽的交付口径：不发起模型
// 请求，仍交付可读中性结论，终态是 boundary 而不是红色故障。
func TestUsageLimitDeliversNeutralBoundary(t *testing.T) {
	fl := &fakeLLM{responses: []*llm.ChatResponse{{Content: "不应被调用"}}}
	a := New(Options{
		LLM: fl, Tools: tools.NewRegistry(), Session: &session.Session{ID: "usage"},
		MaxIterations: 2, MaxToolCalls: 2,
		UsageGuard: NewUsageGuard(UsageLimits{TokenBudgetPerDay: 1}), TurnUserID: "u1",
	})
	answer, _, err := a.Chat(context.Background(), "q")
	if err != nil {
		t.Fatal(err)
	}
	if len(fl.captured) != 0 {
		t.Fatalf("额度不足时不得发起模型请求，实际调用 %d 次", len(fl.captured))
	}
	if !strings.Contains(answer, "USAGE_TOKEN_BUDGET") || !strings.Contains(answer, "本次模型请求未发出") {
		t.Fatalf("额度终态文案不完整: %s", answer)
	}
	if a.turn.TerminalReason != TerminalReasonUsageLimit {
		t.Fatalf("TerminalReason = %q, want %q", a.turn.TerminalReason, TerminalReasonUsageLimit)
	}
	if a.turn.Status != session.TurnDone {
		t.Fatalf("额度边界不应标记失败: %s", a.turn.Status)
	}
}