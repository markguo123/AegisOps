package agent

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// 基础对话额度（V4.1.0 步骤 2）。额度是平台侧按用户计量的运行约束，
// 不是授权：额度用尽只限制本轮继续调用模型，不改变任何 Kubernetes 权限。
const (
	TerminalReasonUsageLimit = "USAGE_LIMIT"

	UsageCodeRate        = "USAGE_RATE_LIMIT"
	UsageCodeConcurrency = "USAGE_CONCURRENCY_LIMIT"
	UsageCodeTokenBudget = "USAGE_TOKEN_BUDGET"
)

// UsageLimits 是一组按用户生效的额度。零值表示不限制该维度。
type UsageLimits struct {
	// RequestsPerMinute 是每个用户在滑动一分钟窗口内可以发起的对话回合数。
	RequestsPerMinute int
	// ConcurrentTurns 是每个用户同时进行中的对话回合数上限。
	ConcurrentTurns int
	// TokenBudgetPerDay 是每个用户每个自然日的模型 token 上限（输入+输出）。
	TokenBudgetPerDay int
}

// IsZero 表示三个维度都不限制。
func (l UsageLimits) IsZero() bool {
	return l.RequestsPerMinute <= 0 && l.ConcurrentTurns <= 0 && l.TokenBudgetPerDay <= 0
}

// UsageLimitError 是额度不足的稳定分类错误。Code 进入审计与前端提示，
// Message 是面向用户的中性说明（含恢复条件），不是故障报错。
type UsageLimitError struct {
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *UsageLimitError) Error() string { return e.Message }

// usageLimitCode 返回额度错误的稳定分类码，供审计与前端提示使用。
func usageLimitCode(err error) string {
	var limitErr *UsageLimitError
	if errors.As(err, &limitErr) && limitErr.Code != "" {
		return limitErr.Code
	}
	return TerminalReasonUsageLimit
}

// UsageGuard 按用户维护请求速率、并发回合与自然日 token 用量。
// 同一个实例必须跨回合共享（service 层持有），否则并发与日额度都不成立。
type UsageGuard struct {
	limits UsageLimits

	mu    sync.Mutex
	users map[string]*userUsage

	// now 可注入，测试用于控制滑动窗口与自然日边界。
	now func() time.Time
}

type userUsage struct {
	requests    []time.Time
	activeTurns int
	dayStart    time.Time
	usedTokens  int
	// reservedTokens 是所有进行中回合尚未结算的预留，防止并发回合各自
	// 通过预检后合计超支。
	reservedTokens int
}

// NewUsageGuard 创建额度守卫；limits 全为 0 时仍返回实例，便于调用方统一装配。
func NewUsageGuard(limits UsageLimits) *UsageGuard {
	return &UsageGuard{limits: limits, users: map[string]*userUsage{}, now: time.Now}
}

// Limits 返回配置的额度。
func (g *UsageGuard) Limits() UsageLimits { return g.limits }

// BeginTurn 为一个用户开启回合：先检查并发与速率，再登记占用。
// 返回的 UsageTurn 必须在回合结束时调用 End（通常 defer）。
func (g *UsageGuard) BeginTurn(userID string) (*UsageTurn, error) {
	if g == nil || g.limits.IsZero() {
		return nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	u := g.user(userID, now)
	g.pruneRequests(u, now)

	if limit := g.limits.ConcurrentTurns; limit > 0 && u.activeTurns >= limit {
		return nil, &UsageLimitError{
			Code: UsageCodeConcurrency,
			Message: fmt.Sprintf("当前已有 %d 个对话回合在进行（USAGE_CONCURRENCY_LIMIT），每个用户最多同时进行 %d 个回合。"+
				"请等待现有回合结束后再发送；本轮没有调用模型，也没有产生任何集群操作。", u.activeTurns, limit),
		}
	}
	if limit := g.limits.RequestsPerMinute; limit > 0 && len(u.requests) >= limit {
		wait := time.Minute - now.Sub(u.requests[0])
		if wait < time.Second {
			wait = time.Second
		}
		return nil, &UsageLimitError{
			Code: UsageCodeRate,
			Message: fmt.Sprintf("请求过于频繁（USAGE_RATE_LIMIT）：每个用户每分钟最多 %d 个对话回合。"+
				"请在约 %d 秒后重试；本轮没有调用模型，也没有产生任何集群操作。", limit, int(math.Ceil(wait.Seconds()))),
			RetryAfter: wait,
		}
	}
	if limit := g.limits.TokenBudgetPerDay; limit > 0 && u.usedTokens >= limit {
		return nil, &UsageLimitError{
			Code:    UsageCodeTokenBudget,
			Message: tokenBudgetMessage(limit, u.usedTokens),
		}
	}

	u.requests = append(u.requests, now)
	u.activeTurns++
	return &UsageTurn{guard: g, userID: userID}, nil
}

// Reserve 在模型调用前预留 token 额度。预留失败表示本次调用会超出日预算，
// 此时不应发起请求；预留本身不消耗额度，Settle 时按真实用量结算。
func (t *UsageTurn) Reserve(tokens int) error {
	if t == nil || t.guard == nil {
		return nil
	}
	limit := t.guard.limits.TokenBudgetPerDay
	if limit <= 0 || tokens <= 0 {
		return nil
	}
	g := t.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	u := g.user(t.userID, g.now())
	if u.usedTokens+u.reservedTokens+tokens > limit {
		return &UsageLimitError{
			Code:    UsageCodeTokenBudget,
			Message: tokenBudgetMessage(limit, u.usedTokens+u.reservedTokens),
		}
	}
	u.reservedTokens += tokens
	t.reserved += tokens
	return nil
}

// Settle 按模型返回的真实用量结算，并释放未使用的预留。
func (t *UsageTurn) Settle(actual int) {
	if t == nil || t.guard == nil {
		return
	}
	g := t.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	u := g.user(t.userID, g.now())
	if actual > 0 {
		u.usedTokens += actual
	}
	u.reservedTokens -= t.reserved
	if u.reservedTokens < 0 {
		u.reservedTokens = 0
	}
	t.reserved = 0
}

// End 释放并发占用与未结算预留；重复调用无副作用。
func (t *UsageTurn) End() {
	if t == nil || t.guard == nil || t.ended {
		return
	}
	t.ended = true
	g := t.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	u, ok := g.users[t.userID]
	if !ok {
		return
	}
	if u.activeTurns > 0 {
		u.activeTurns--
	}
	u.reservedTokens -= t.reserved
	if u.reservedTokens < 0 {
		u.reservedTokens = 0
	}
	t.reserved = 0
}

// UsageTurn 是一次对话回合的额度占用凭证。
type UsageTurn struct {
	guard    *UsageGuard
	userID   string
	reserved int
	ended    bool
}

func (g *UsageGuard) user(userID string, now time.Time) *userUsage {
	u, ok := g.users[userID]
	day := dayStart(now)
	if !ok {
		u = &userUsage{dayStart: day}
		g.users[userID] = u
		return u
	}
	if day.After(u.dayStart) {
		u.dayStart = day
		u.usedTokens = 0
	}
	return u
}

func (g *UsageGuard) pruneRequests(u *userUsage, now time.Time) {
	cutoff := now.Add(-time.Minute)
	i := 0
	for ; i < len(u.requests); i++ {
		if u.requests[i].After(cutoff) {
			break
		}
	}
	if i > 0 {
		u.requests = append(u.requests[:0], u.requests[i:]...)
	}
}

func dayStart(now time.Time) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
}

func tokenBudgetMessage(limit, used int) string {
	return fmt.Sprintf("今日模型用量额度已用尽（USAGE_TOKEN_BUDGET）：每个用户每日上限 %d tokens，已用约 %d tokens。"+
		"额度按自然日统计，次日 00:00 自动恢复；当日如需继续，请联系平台管理员调整 agent.usage.token_budget_per_day。"+
		"本次模型请求未发出，先前已完成的操作仍以工具记录为准。", limit, used)
}
