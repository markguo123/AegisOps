package executor

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
)

// 只读租约默认边界（[容器内执行与只读判定.md] §3）：
// TTL 10 分钟、最多 20 次、单次输出 ≤256KiB。
const (
	defaultExecLeaseTTL            = 10 * time.Minute
	defaultExecLeaseMaxCalls       = 20
	defaultExecLeaseMaxOutputBytes = 256 * 1024
)

// ReadOnlyGrant 是人工批准一次"结构合法但无法证明只读"的 Pod 诊断后，
// 由服务端签发的只读租约。它不是会话缓存、批量批准或跳过权限：
// 窗口内每条命令仍重新执行 Normalize、只读证明、目标绑定、RBAC 预检与输出限制，
// 并逐条审计；写命令、解释器、脚本、敏感路径、目标隔离失败永不适用。
type ReadOnlyGrant struct {
	ID        string `json:"id"`
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	PodUID    string `json:"podUid"`
	Container string `json:"container"`
	// Snapshot 绑定准备阶段的 Pod 身份摘要（UID、容器 ID、重启次数、PodSpec），
	// 任一变化即视为目标已重建，租约失效。
	Snapshot string `json:"snapshot"`
	// Program 是命令族（argv[0] 的 basename）。租约按命令族签发，不按整条 argv。
	Program            string `json:"program"`
	PayloadRuleVersion string `json:"payloadRuleVersion"`
	Approver           string `json:"approver,omitempty"`
	ApprovalID         string `json:"approvalId,omitempty"`
	// Session/User 只在内存中用于隔离租约归属，不进入展示与审计正文。
	Session        string    `json:"-"`
	User           string    `json:"-"`
	CreatedAt      time.Time `json:"createdAt"`
	ExpiresAt      time.Time `json:"expiresAt"`
	RemainingCalls int       `json:"remainingCalls"`
	MaxOutputBytes int       `json:"maxOutputBytes"`
	RevokedAt      time.Time `json:"revokedAt,omitempty"`
}

// execLeaseStore 是只读租约的内存实现。接口按"签发/命中/扣减/撤销"拆分，
// 以便后续替换为持久化实现时不改动执行器调用点。
type execLeaseStore struct {
	mu             sync.Mutex
	ttl            time.Duration
	maxCalls       int
	maxOutputBytes int
	grants         map[string]*ReadOnlyGrant
}

func newExecLeaseStore() *execLeaseStore {
	return &execLeaseStore{
		ttl:            defaultExecLeaseTTL,
		maxCalls:       defaultExecLeaseMaxCalls,
		maxOutputBytes: defaultExecLeaseMaxOutputBytes,
		grants:         map[string]*ReadOnlyGrant{},
	}
}

func execLeaseKey(g *ReadOnlyGrant) string {
	return g.Session + "\x00" + g.User + "\x00" + g.Cluster + "\x00" + g.Namespace + "\x00" + g.Pod + "\x00" + g.Program
}

// leaseEligible 只对"结构合法但无法证明只读"的诊断签发租约。
// 已被结构证明只读的命令本就自动执行；被管理员显式停用自动批准的二进制
// 也不因租约重新获得自动执行能力。
func leaseEligible(req cmdplan.PodExecRequest) bool {
	return len(req.Argv) > 0 && !cmdplan.PodExecAutoReadOnly(req)
}

func leaseProgram(req cmdplan.PodExecRequest) string {
	return path.Base(req.Argv[0])
}

// issue 签发（或刷新）一条租约。同一会话/用户/目标/命令族只保留一条，
// 新的批准覆盖旧边界，避免无限累积。
func (s *execLeaseStore) issue(g *ReadOnlyGrant) *ReadOnlyGrant {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	g.ID = newLeaseID()
	g.CreatedAt = now
	g.ExpiresAt = now.Add(s.ttl)
	g.RemainingCalls = s.maxCalls
	g.MaxOutputBytes = s.maxOutputBytes
	g.RevokedAt = time.Time{}
	s.grants[execLeaseKey(g)] = g
	return g
}

// lookup 报告是否存在仍然有效的租约，不扣减次数（供准备阶段判定是否需要审批）。
func (s *execLeaseStore) lookup(session, user, cluster, namespace, pod, podUID, container, program, snapshot string, now time.Time) (ReadOnlyGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	g, ok := s.grants[execLeaseKey(&ReadOnlyGrant{Session: session, User: user, Cluster: cluster, Namespace: namespace, Pod: pod, Program: program})]
	if !ok || !grantValidLocked(g, podUID, container, snapshot, now) {
		return ReadOnlyGrant{}, false
	}
	return *g, true
}

// consume 扣减一次调用额度并返回执行边界。租约在准备与执行之间被替换或撤销时同样失效。
func (s *execLeaseStore) consume(g *ReadOnlyGrant, now time.Time) (ReadOnlyGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	cur, ok := s.grants[execLeaseKey(g)]
	if !ok || cur.ID != g.ID || !grantValidLocked(cur, g.PodUID, g.Container, g.Snapshot, now) {
		return ReadOnlyGrant{}, false
	}
	cur.RemainingCalls--
	return *cur, true
}

func grantValidLocked(g *ReadOnlyGrant, podUID, container, snapshot string, now time.Time) bool {
	if !g.RevokedAt.IsZero() || g.RemainingCalls <= 0 {
		return false
	}
	if !now.Before(g.ExpiresAt) {
		return false
	}
	return g.PodUID == podUID && g.Container == container && g.Snapshot == snapshot &&
		g.PayloadRuleVersion == cmdplan.PodExecPolicyVersion
}

func (s *execLeaseStore) pruneLocked(now time.Time) {
	for key, g := range s.grants {
		if g.RemainingCalls <= 0 || !now.Before(g.ExpiresAt) || !g.RevokedAt.IsZero() {
			delete(s.grants, key)
		}
	}
}

// revokeSession 撤销某会话的全部租约（审批被拒绝、显式取消时调用）。
func (s *execLeaseStore) revokeSession(session string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key, g := range s.grants {
		if g.Session == session {
			delete(s.grants, key)
			n++
		}
	}
	return n
}

// revokeTarget 撤销某 Pod 的全部租约（撤权或目标变化时调用）。
func (s *execLeaseStore) revokeTarget(namespace, pod string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key, g := range s.grants {
		if g.Namespace == namespace && g.Pod == pod {
			delete(s.grants, key)
			n++
		}
	}
	return n
}

func newLeaseID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("lease-%d", time.Now().UnixNano())
	}
	return "lease-" + hex.EncodeToString(b)
}
