// Package sessionapi 实现企业平台会话（Chat Session）HTTP/SSE API：
// 会话增删改查、置顶改名、Chat 运行与停止、审批回传与事件流。
// 底层复用 service.ChatService；所有会话访问由认证主体与 owner 约束。
package sessionapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/audit"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/decision"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/permission"
	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// chatService 是会话 API 依赖的最小应用服务接口（service.ChatService 满足）。
type chatService interface {
	Chat(ctx context.Context, req service.ChatRequest, respond <-chan string) (<-chan service.ChatEvent, error)
	GetSession(id string) (*session.Session, error)
	GetOrCreateSessionForUser(id, userID, namespace, model string) (*session.Session, error)
	ListSessions() ([]session.Session, error)
	ListSessionsForUser(userID string) ([]session.Session, error)
	DeleteSession(id string) error
	RenameSession(id, name string) error
	PinSession(id string, pinned bool) error
}

// PrincipalResolver 从 Bearer Token 解析当前用户与角色。
type PrincipalResolver func(ctx context.Context, token string) (*store.User, *store.Role, error)

// ScopeResolver 解析当前用户可访问的 Kubernetes 资源范围。
type ScopeResolver func(ctx context.Context, user *store.User, role *store.Role) (*tools.AccessScope, error)

type requestPrincipal struct {
	recheck func(context.Context) (*store.User, *store.Role, error)
	User    *store.User
	Role    *store.Role
}

type principalContextKey struct{}

func withPrincipal(ctx context.Context, principal requestPrincipal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

func principalFrom(r *http.Request) (requestPrincipal, bool) {
	principal, ok := r.Context().Value(principalContextKey{}).(requestPrincipal)
	return principal, ok && principal.User != nil
}

func (p requestPrincipal) canReadAllSessions() bool {
	return p.Role != nil && permission.HasPermission(p.Role.Permissions, permission.ChatReadAll)
}

func (p requestPrincipal) canManageAllSessions() bool {
	return p.Role != nil && permission.HasPermission(p.Role.Permissions, permission.ChatManageAll)
}

// sseEmitter 是可为 ChatService 挂载提交后广播与终止帧钩子的可选接口。
type sseEmitter interface {
	SetSink(sink func(sse.Event))
}

type fatalEmitter interface {
	SetFatal(fn func(sessionID string, data sse.FatalData))
}

// chatDisplay 是 ChatService 的可选展示读取能力（规范快照与游标补齐）。
type chatDisplay interface {
	Snapshot(ctx context.Context, sessionID string, turnLimit int, target ...string) (sse.Snapshot, error)
	EventsAfter(ctx context.Context, sessionID string, cursor uint64, limit int) ([]sse.Event, error)
	Head(ctx context.Context, sessionID string) (head, floor uint64, err error)
}

// chatMigrator 把旧会话按需转换为规范展示对象（幂等）。
type chatMigrator interface {
	EnsureChatDisplay(ctx context.Context, sessionID string) error
}

// Broadcaster 每会话一个：只负责唤醒与扇出“已提交”的 SSE 帧。
// 业务事实以数据库事件日志为准，丢失一次唤醒不影响收尾（心跳核对 head）。
type Broadcaster struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func newBroadcaster() *Broadcaster {
	return &Broadcaster{clients: map[chan []byte]struct{}{}}
}

func (b *Broadcaster) add() chan []byte {
	ch := make(chan []byte, 128)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *Broadcaster) remove(ch chan []byte) {
	b.mu.Lock()
	delete(b.clients, ch)
	b.mu.Unlock()
}

// broadcast 投递一帧；缓冲满时直接断连（关闭通道），由客户端带游标重连补齐，
// 不静默丢弃后继续使用残缺内容。
func (b *Broadcaster) broadcast(frame []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.clients {
		select {
		case ch <- frame:
		default:
			close(ch)
			delete(b.clients, ch)
		}
	}
}

// Server 是 Web chat HTTP 服务。
type confirmationTicket struct {
	workerSpec *store.ExecutionSpec
	command    string
	operation  audit.Operation
	id         string
	expires    time.Time
	reply      chan string
}

type Server struct {
	questions     map[string]*decision.Pending
	questionViews map[string]decision.Question
	tickets       map[string]confirmationTicket
	chat          chatService
	model         string
	platform      *service.PlatformAccess
	runtimeCancel func(context.Context, string, string) error
	runtimeDecide func(context.Context, string, string, string, string, uint64) error
	scope         ScopeResolver
	// audit 写跨用户会话操作留痕（U-06）；nil 时跳过，不影响业务请求。
	audit AuditSink
	// ownerNames 仅在管理员跨用户读列表时解析 owner 展示名；nil 或失败时前端
	// 回退到稳定 ownerId，不影响列表本身。
	ownerNames func(context.Context) (map[string]string, error)

	mu           sync.Mutex
	approvalMu   sync.Mutex
	broadcasters map[string]*Broadcaster
	pending      map[string]chan string        // sessionID → 当前 Chat 的审批响应通道
	runs         map[string]context.CancelFunc // sessionID → 当前 Chat 运行取消函数
	branching    map[string]bool
	// idempotency 是非持久 ChatService 桩的兼容回退；平台真实服务使用
	// store 中的持久映射。键按用户 + 操作 + 客户端键隔离。
	idempotency map[string]idempotencyEntry
}

type idempotencyEntry struct {
	fingerprint string
	sessionID   string
	turnID      string
	status      session.TurnStatus
	expires     time.Time
	invalidated bool
}

const idempotencyTTL = 24 * time.Hour

// New 创建会话 API 服务。
func New(chat chatService, model string) *Server {
	s := &Server{
		chat:         chat,
		model:        model,
		broadcasters: map[string]*Broadcaster{},
		tickets:      map[string]confirmationTicket{}, pending: map[string]chan string{},
		runs:        map[string]context.CancelFunc{},
		idempotency: map[string]idempotencyEntry{},
	}
	// 只广播已提交的语义事件：事件 id 与 seq 由存储事务分配，广播层不改写。
	if em, ok := chat.(sseEmitter); ok {
		em.SetSink(func(e sse.Event) {
			if e.SessionID == "" {
				return
			}
			s.broadcaster(e.SessionID).broadcast(sse.EventFrame(e))
		})
	}
	// 输出无法可靠保存：发送非持久 stream.fatal 并断开订阅者，由客户端重新同步。
	if fm, ok := chat.(fatalEmitter); ok {
		fm.SetFatal(func(sessionID string, data sse.FatalData) {
			if sessionID == "" {
				return
			}
			s.broadcaster(sessionID).broadcast(sse.ControlFrameBytes(sse.NewFatalFrame(sessionID, data)))
		})
	}
	return s
}

// WithScopeResolver 为平台 Chat 注入执行前资源范围判定。
func (s *Server) WithScopeResolver(resolve ScopeResolver) *Server {
	s.scope = resolve
	return s
}

// WithOwnerNames 注入会话 owner 展示名解析（仅用于管理员跨用户列表）。
func (s *Server) WithOwnerNames(resolve func(context.Context) (map[string]string, error)) *Server {
	s.ownerNames = resolve
	return s
}

func (s *Server) WithPlatformAccess(p *service.PlatformAccess) *Server { s.platform = p; return s }

func (s *Server) WithChatRuntime(cancel func(context.Context, string, string) error) *Server {
	s.runtimeCancel = cancel
	return s
}

func (s *Server) WithRuntimeApprovals(decide func(context.Context, string, string, string, string, uint64) error) *Server {
	s.runtimeDecide = decide
	return s
}

// Handler 返回路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	mux.HandleFunc("GET /api/v1/sessions/models", s.handleChatModels)
	mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/rename", s.handleRenameSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/pin", s.handlePinSession)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.handleDeleteSession)
	mux.HandleFunc("GET /api/v1/sessions/{id}/stream", s.handleStream)
	mux.HandleFunc("GET /api/v1/sessions/{id}/timeline", s.handleTimeline)
	mux.HandleFunc("GET /api/v1/sessions/{id}/question", s.handleQuestion)
	mux.HandleFunc("POST /api/v1/sessions/{id}/question", s.handleQuestion)
	mux.HandleFunc("POST /api/v1/sessions/{id}/send-message", s.handleSendMessage)
	mux.HandleFunc("POST /api/v1/sessions/{id}/approve", s.handleApprove)
	mux.HandleFunc("POST /api/v1/sessions/{id}/cancel", s.handleCancel)
	mux.HandleFunc("POST /api/v1/sessions/{id}/branch", s.handleBranch)
	mux.HandleFunc("GET /api/v1/sessions/{id}/branch", s.handleBranchOrigin)
	mux.HandleFunc("POST /api/v1/sessions/{id}/secret/reveal", s.handleRevealSecret)
	mux.HandleFunc("POST /api/v1/sessions/{id}/environment-summary", s.handleEnvironmentSummary)
	return mux
}

// AuthenticatedHandler 为四期平台入口：先校验 Bearer Token，再把用户身份
// 注入请求上下文。会话归属判定与 Chat 本体都在该身份下执行。
func (s *Server) AuthenticatedHandler(resolve PrincipalResolver) http.Handler {
	next := s.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		token := bearerToken(r)
		recheck := func(ctx context.Context) (*store.User, *store.Role, error) { return resolve(ctx, token) }
		user, role, err := recheck(r.Context())
		if err != nil || user == nil || role == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), requestPrincipal{
			recheck: recheck, User: user,
			Role: role,
		})))
	})
}

func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	value := r.Header.Get("Authorization")
	if len(value) <= len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(value[len(prefix):])
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFrom(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	if s.platform != nil && principal.canReadAllSessions() {
		if s.audit == nil || s.audit(r.Context(), store.AuditEvent{Action: actionAdminSessionRead, EventType: store.AuditEventSession, UserID: principal.User.ID, ResourceKind: "SessionList", Status: "success"}) != nil {
			writeError(w, 503, fmt.Errorf("audit unavailable"))
			return
		}
	}
	var (
		list []session.Session
		err  error
	)
	if principal.canReadAllSessions() {
		list, err = s.chat.ListSessions()
	} else {
		list, err = s.chat.ListSessionsForUser(principal.User.ID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	type item struct {
		Mode      session.Mode `json:"mode,omitempty"`
		ClusterID string       `json:"clusterId,omitempty"`
		OwnerID   string       `json:"ownerId,omitempty"`
		// OwnerName 仅管理员跨用户读列表时回填展示名；缺失时前端用 ownerId 兜底。
		OwnerName    string    `json:"ownerName,omitempty"`
		ID           string    `json:"id"`
		Name         string    `json:"name"`
		State        string    `json:"state"`
		Model        string    `json:"model,omitempty"`
		MessageCount int       `json:"messageCount"`
		LastModified time.Time `json:"lastModified"`
		// P7.5：置顶排序 + 标题自动提取（首条用户意图）。
		Pinned bool `json:"pinned,omitempty"`
		// Token 为会话级 token 用量合计（P2.13）；未装配四期 Store 时省略。
		Token *session.TokenUsage `json:"token,omitempty"`
	}
	// 置顶会话始终排最前；置顶集合内部与非置顶集合内部均按最近活跃降序。
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Pinned != list[j].Pinned {
			return list[i].Pinned
		}
		return list[i].LastModified.After(list[j].LastModified)
	})
	ownerNames := map[string]string{}
	if s.ownerNames != nil && principal.canReadAllSessions() {
		// 展示名解析失败只影响标签，不能阻断列表；前端会用稳定 ownerId 兜底。
		if resolved, err := s.ownerNames(r.Context()); err == nil {
			ownerNames = resolved
		}
	}
	out := make([]item, 0, len(list))
	for _, sess := range list {
		if sess.PendingFirstTurn || (sess.Mode == session.ModeGeneral && sess.TotalMessages() == 0) {
			continue
		}
		if s.platform != nil {
			full, e := s.chat.GetSession(sess.ID)
			if e != nil {
				continue
			}
			mode, e := full.PlatformMode()
			if e != nil {
				continue
			}
			sess.Mode = mode
		}
		if s.platform != nil && !principal.canReadAllSessions() {
			full, e := s.chat.GetSession(sess.ID)
			if e != nil || !s.covered(r.Context(), full, principal.User.ID) {
				out = append(out, item{ID: sess.ID, Name: "权限已变化", State: "restricted", LastModified: sess.LastModified})
				continue
			}
		}
		out = append(out, item{
			Mode: sess.Mode,
			ID:   sess.ID,
			Name: sessionTitle(sess), ClusterID: sess.Cluster, OwnerID: sess.UserID,
			OwnerName:    ownerNames[sess.UserID],
			State:        sess.State,
			Model:        sess.Model,
			MessageCount: sess.TotalMessages(),
			LastModified: sess.LastModified,
			Pinned:       sess.Pinned,
			Token:        s.sessionToken(sess.ID),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ownedSession 允许会话 owner 或持有 chat.manage.all 的 admin 操作会话。
func (s *Server) ownedSession(r *http.Request, id string) (*session.Session, error) {
	principal, ok := principalFrom(r)
	if !ok {
		return nil, session.ErrForbidden
	}
	sess, err := s.chat.GetSession(id)
	if err != nil {
		return nil, err
	}
	if !principal.canManageAllSessions() && sess.UserID != principal.User.ID {
		return nil, session.ErrNotFound
	}
	if s.platform != nil {
		if _, err := sess.PlatformMode(); err != nil {
			return nil, session.ErrNotFound
		}
	}
	return sess, nil
}

// createOwnedSession 创建或获取会话。admin 可通过已存在的 session ID
// 获取任意会话并继续操作。
func (s *Server) createOwnedSession(r *http.Request, id, cluster string) (*session.Session, error) {
	principal, ok := principalFrom(r)
	if !ok {
		return nil, session.ErrForbidden
	}
	sess, err := s.chat.GetSession(id)
	if err == nil {
		if !principal.canManageAllSessions() && sess.UserID != principal.User.ID {
			return nil, session.ErrNotFound
		}
		if cluster != "" && cluster != sess.Cluster {
			return nil, session.ErrForbidden
		}
		return s.readableSession(r, id)
	}
	if !errors.Is(err, session.ErrNotFound) {
		return nil, err
	}
	if s.platform != nil {
		a, e := s.platform.Grants.EffectiveAccess(r.Context(), principal.User.ID, cluster)
		if e != nil || len(a.Coverage().Targets) == 0 {
			return nil, session.ErrForbidden
		}
		creator, ok := s.chat.(interface {
			NewClusterSession(string, string, string, string, []byte) (*session.Session, error)
		})
		if !ok {
			return nil, session.ErrForbidden
		}
		data, e := json.Marshal(a.Coverage())
		if e != nil {
			return nil, e
		}
		return creator.NewClusterSession(id, principal.User.ID, cluster, s.model, data)
	}
	sess, err = s.chat.GetOrCreateSessionForUser(id, principal.User.ID, "", s.model)
	if errors.Is(err, session.ErrForbidden) {
		return nil, session.ErrNotFound
	}
	return sess, err
}

// readableSession 允许 owner 读取；持有会话读取或管理权限的 admin
// 可读取任意历史与事件流。
func (s *Server) readableSession(r *http.Request, id string) (*session.Session, error) {
	principal, ok := principalFrom(r)
	if !ok {
		return nil, session.ErrForbidden
	}
	sess, err := s.chat.GetSession(id)
	if err != nil {
		return nil, err
	}
	if s.platform != nil {
		if _, err := sess.PlatformMode(); err != nil {
			return nil, session.ErrNotFound
		}
	}
	if !principal.canReadAllSessions() && s.platform != nil && !s.covered(r.Context(), sess, principal.User.ID) {
		return nil, session.ErrNotFound
	}
	if principal.canReadAllSessions() || principal.canManageAllSessions() || sess.UserID == principal.User.ID {
		return sess, nil
	}
	return nil, session.ErrNotFound
}

func (s *Server) covered(ctx context.Context, sess *session.Session, uid string) bool {
	if sess.Mode == session.ModeGeneral {
		_, err := sess.PlatformMode()
		return err == nil && sess.UserID == uid
	}
	var c authz.Coverage
	if json.Unmarshal(sess.Coverage, &c) != nil || c.ClusterID != sess.Cluster {
		return false
	}
	a, err := s.platform.Grants.EffectiveAccess(ctx, uid, c.ClusterID)
	return err == nil && c.CoveredBy(a)
}
func writeSessionAccessError(w http.ResponseWriter, err error) {
	if errors.Is(err, session.ErrNotFound) || errors.Is(err, session.ErrForbidden) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}

// sessionTitle 返回会话列表展示标题（P7.5）。P8.6 起判定逻辑搬到
// session.Session.DisplayTitle：列表走数据库索引列时正文缺席，标题必须能在
// 「读不到 messages」的情况下仍给出同一个结果，因此放在会话类型上、由写入侧
// 固化快照，而不是留在 Web 层现算。
func sessionTitle(sess session.Session) string {
	return sess.DisplayTitle()
}

// sessionToken 读取会话级 token 用量合计（P2.13）；未装配 Store 或读取失败时返回 nil，
// 由前端退化为"不展示统计"，避免把读不到当成 0。
func (s *Server) sessionToken(sessionID string) *session.TokenUsage {
	provider, ok := s.chat.(service.SessionTokenizer)
	if !ok {
		return nil
	}
	usage, err := provider.SessionTokenUsage(context.Background(), sessionID)
	if err != nil {
		slog.Warn("sessionapi: 读取会话 token 用量失败", "session", sessionID, "error", err)
		return nil
	}
	if usage.IsZero() {
		return nil
	}
	return &usage
}

var errGeneralConversationUnavailable = errors.New("general conversation unavailable")

type createSessionBody struct {
	Mode      session.Mode `json:"mode"`
	Namespace string       `json:"namespace"`
	ClusterID string       `json:"clusterId"`
	ID        string       `json:"id"`
	Name      string       `json:"name"`
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var body createSessionBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, 400, err)
		return
	}
	if body.Mode != "" && body.Mode != session.ModeGeneral && body.Mode != session.ModeCluster ||
		body.Mode == session.ModeGeneral && (body.ClusterID != "" || body.Namespace != "") ||
		body.Mode == session.ModeCluster && body.ClusterID == "" {
		writeError(w, 400, fmt.Errorf("invalid session mode or target"))
		return
	}
	caller, ok := principalFrom(r)
	if !ok || caller.User == nil {
		writeSessionAccessError(w, session.ErrForbidden)
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idemKey) > 128 {
		writeError(w, 400, fmt.Errorf("Idempotency-Key is too long"))
		return
	}
	var sess *session.Session
	var err error
	switch {
	case idemKey != "" && (body.Mode == session.ModeGeneral || s.platform != nil):
		creator, ok := s.chat.(sessionIdempotentCreator)
		if !ok {
			err = errIdempotencyUnavailable
			break
		}
		sess, err = s.createSessionIdempotent(r, creator, caller, body, idemKey)
	case idemKey != "":
		sess, err = s.createSessionFallbackIdempotent(r, body, caller, idemKey)
	default:
		sess, err = s.createSessionByMode(r, body, caller)
	}
	if err != nil {
		writeCreateSessionError(w, err)
		return
	}
	// admin 经 chat.manage.all 续用他人会话同样要留痕。
	if !s.recordCrossUserAction(r, sess, actionAdminSessionRead, store.AuditEventSession, nil) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	if body.Name != "" && body.Name != sess.Name {
		if err := s.chat.RenameSession(sess.ID, body.Name); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		sess.Name = body.Name
	}
	writeJSON(w, http.StatusOK, sess)
}

func writeCreateSessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, fmt.Errorf("idempotency key reused with different target or mode"))
	case errors.Is(err, store.ErrIdempotencyExpired):
		writeError(w, http.StatusConflict, fmt.Errorf("idempotency key expired or invalidated"))
	case errors.Is(err, store.ErrExists):
		writeError(w, http.StatusConflict, fmt.Errorf("session id already exists"))
	case errors.Is(err, errIdempotencyUnavailable), errors.Is(err, errGeneralConversationUnavailable):
		writeError(w, http.StatusServiceUnavailable, err)
	default:
		writeSessionAccessError(w, err)
	}
}

// handleGetSession reads an existing session without creation parameters.
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.readableSession(r, r.PathValue("id"))
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionRead, store.AuditEventSession, nil) {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("audit unavailable"))
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) createSessionByMode(r *http.Request, body createSessionBody, caller requestPrincipal) (*session.Session, error) {
	if body.Mode == session.ModeGeneral {
		if body.ID != "" {
			sess, err := s.chat.GetSession(body.ID)
			if err != nil && !errors.Is(err, session.ErrNotFound) {
				return nil, err
			}
			if err == nil {
				if sess.Mode != session.ModeGeneral || sess.UserID != caller.User.ID {
					return nil, session.ErrNotFound
				}
				return s.readableSession(r, sess.ID)
			}
		}
		creator, ok := s.chat.(interface {
			NewGeneralSession(string, string, string) (*session.Session, error)
		})
		if !ok {
			return nil, errGeneralConversationUnavailable
		}
		return creator.NewGeneralSession(body.ID, caller.User.ID, s.model)
	}
	if s.platform != nil && body.ClusterID == "" {
		return nil, fmt.Errorf("session mode and target required")
	}
	sess, err := s.createOwnedSession(r, body.ID, body.ClusterID)
	if err == nil && sess.Mode == session.ModeGeneral {
		return nil, session.ErrForbidden
	}
	return sess, err
}

func (s *Server) createSessionIdempotent(r *http.Request, creator sessionIdempotentCreator, caller requestPrincipal, body createSessionBody, key string) (*session.Session, error) {
	req := service.SessionCreateRequest{
		ID: body.ID, UserID: caller.User.ID, Model: s.model,
		Namespace: body.Namespace, IdempotencyKey: key,
	}
	mode := body.Mode
	if mode == "" {
		mode = session.ModeCluster
	}
	req.Mode = mode
	if mode == session.ModeCluster {
		req.Cluster = body.ClusterID
	}
	if lookup, ok := s.chat.(sessionIdempotentLookup); ok {
		hit, err := lookup.LookupCreateSessionIdempotency(r.Context(), req)
		if err != nil {
			return nil, err
		}
		if hit != nil {
			if hit.UserID != caller.User.ID {
				return nil, session.ErrNotFound
			}
			return s.readableSession(r, hit.ID)
		}
	}
	if mode == session.ModeCluster {
		if s.platform == nil || s.platform.Grants == nil {
			return nil, session.ErrForbidden
		}
		access, err := s.platform.Grants.EffectiveAccess(r.Context(), caller.User.ID, body.ClusterID)
		if err != nil || len(access.Coverage().Targets) == 0 {
			return nil, session.ErrForbidden
		}
		coverage, err := json.Marshal(access.Coverage())
		if err != nil {
			return nil, err
		}
		req.Coverage = coverage
	}
	sess, _, err := creator.CreateSessionIdempotent(r.Context(), req)
	if err != nil {
		return nil, err
	}
	if sess.UserID != caller.User.ID {
		return nil, session.ErrNotFound
	}
	if _, err := s.readableSession(r, sess.ID); err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *Server) createSessionFallbackIdempotent(r *http.Request, body createSessionBody, caller requestPrincipal, key string) (*session.Session, error) {
	scope := idempotencyScopeKey(caller.User.ID, store.IdempotencyOperationCreateSession, key)
	fingerprint := fallbackIdempotencyFingerprint(caller.User.ID, store.IdempotencyOperationCreateSession,
		createRequestFingerprint(body.Mode, body.ClusterID, body.Namespace))
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.idempotency[scope]; ok {
		now := time.Now()
		if entry.invalidated || !now.Before(entry.expires) {
			if !entry.invalidated {
				entry.invalidated = true
				s.idempotency[scope] = entry
			}
			return nil, store.ErrIdempotencyExpired
		}
		if entry.fingerprint != fingerprint {
			return nil, store.ErrIdempotencyConflict
		}
		sess, err := s.chat.GetSession(entry.sessionID)
		if err != nil || sess.UserID != caller.User.ID {
			entry.invalidated = true
			s.idempotency[scope] = entry
			return nil, store.ErrIdempotencyExpired
		}
		return sess, nil
	}
	sess, err := s.createSessionByMode(r, body, caller)
	if err != nil {
		return nil, err
	}
	sess.PendingFirstTurn = true
	s.idempotency[scope] = idempotencyEntry{
		fingerprint: fingerprint, sessionID: sess.ID,
		expires: time.Now().Add(idempotencyTTL),
	}
	return sess, nil
}

func (s *Server) handleRenameSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if body.Name == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("name must not be empty"))
		return
	}
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionRename, store.AuditEventSession, map[string]any{"name": body.Name}) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	if err := s.chat.RenameSession(id, body.Name); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "name": body.Name})
}

// handlePinSession 置顶/取消置顶会话（P7.5）。
func (s *Server) handlePinSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Pinned bool `json:"pinned"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionPin, store.AuditEventSession, map[string]any{"pinned": body.Pinned}) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	if err := s.chat.PinSession(id, body.Pinned); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "pinned": body.Pinned})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionDelete, store.AuditEventSession, nil) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	if err := s.chat.DeleteSession(id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 审计在内存态清理前写：删除后已无法从会话里取回 owner。
	s.mu.Lock()
	if cancel, ok := s.runs[id]; ok {
		cancel()
	}
	delete(s.broadcasters, id)
	delete(s.pending, id)
	delete(s.runs, id)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

// PublishRuntimeDelta only reaches current browser subscriptions.
func (s *Server) PublishRuntimeDelta(ctx context.Context, id string, data sse.RuntimeDelta) {
	s.mu.Lock()
	b := s.broadcasters[id]
	s.mu.Unlock()
	if b == nil {
		return
	}
	display, ok := s.chat.(chatDisplay)
	if !ok {
		return
	}
	snapshot, err := display.Snapshot(ctx, id, 1, data.TurnID)
	if err != nil {
		return
	}
	for _, item := range snapshot.Items {
		m := item.Message
		if m == nil || m.MessageID != data.Delta.MessageID || m.TurnID != data.TurnID ||
			m.Status != sse.MessageStreaming || m.Role != "assistant" {
			continue
		}
		for _, part := range m.Parts {
			if part.PartID == data.Delta.PartID && part.Type == sse.PartText && data.Delta.Index >= part.LastIndex {
				b.broadcast(sse.ControlFrameBytes(sse.ControlFrame{EventType: sse.FrameRuntimeDelta, SessionID: id, Data: data}))
				return
			}
		}
	}
}

// handleStream 以协议 v2 推送会话事件：无游标先发规范快照，有游标先补齐日志再订阅。
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("streaming unsupported"))
		return
	}
	// 旧协议客户端明确拒绝，不混发旧帧（方案 25 §9.1）。
	if r.URL.Query().Get("protocol") != "2" {
		writeUpgradeRequired(w)
		return
	}
	sess, err := s.readableSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionRead, store.AuditEventSession, nil) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	display, ok := s.chat.(chatDisplay)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("chat display store unavailable"))
		return
	}
	// 旧会话在首次读取时按需转换（幂等，失败不阻塞读取：仍可退化为空快照）。
	if migrator, ok := s.chat.(chatMigrator); ok {
		if err := migrator.EnsureChatDisplay(r.Context(), id); err != nil {
			slog.Warn("sessionapi: 旧会话展示转换失败", "session", id, "error", err)
		}
	}
	cursor, hasCursor, err := requestedCursor(r, id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	b := s.broadcaster(id)
	ch := b.add()
	defer b.remove(ch)

	write := func(frame []byte) bool {
		if len(frame) == 0 {
			return true
		}
		if _, err := w.Write(frame); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	installSnapshot := func() bool {
		snap, err := display.Snapshot(r.Context(), id, 30)
		if err != nil {
			slog.Warn("sessionapi: 读取规范快照失败", "session", id, "error", err)
			write(sse.ControlFrameBytes(sse.NewFatalFrame(id, sse.FatalData{
				Code: "SNAPSHOT_UNAVAILABLE", Message: "无法读取会话快照", Retryable: true,
			})))
			return false
		}
		cursor = snap.Cursor
		hasCursor = true
		return write(sse.ControlFrameBytes(sse.NewSnapshotFrame(snap)))
	}
	if !hasCursor {
		if !installSnapshot() {
			return
		}
	}
	// 登记订阅之后再读日志：通知只负责唤醒，事实永远来自数据库。
	if hasCursor {
		head, floor, err := display.Head(r.Context(), id)
		if err != nil {
			write(sse.ControlFrameBytes(sse.NewFatalFrame(id, sse.FatalData{Code: "HEAD_UNAVAILABLE", Message: "无法读取会话水位", Retryable: true})))
			return
		}
		if cursor < floor || cursor > head {
			write(sse.ControlFrameBytes(sse.NewResetRequiredFrame(id, sse.ResetRequiredData{Reason: "cursor_out_of_replay_window", Cursor: head})))
			if !installSnapshot() {
				return
			}
		}
	}
	catchUp := func() bool {
		for {
			if !s.canStream(r, sess) {
				return false
			}
			events, err := display.EventsAfter(r.Context(), id, cursor, 200)
			if err != nil {
				if errors.Is(err, store.ErrChatReplayUnavailable) {
					write(sse.ControlFrameBytes(sse.NewResetRequiredFrame(id, sse.ResetRequiredData{Reason: "cursor_out_of_replay_window"})))
					return installSnapshot()
				}
				slog.Warn("sessionapi: 读取事件日志失败", "session", id, "error", err)
				write(sse.ControlFrameBytes(sse.NewFatalFrame(id, sse.FatalData{Code: "REPLAY_UNAVAILABLE", Message: "读取会话事件失败", Retryable: true})))
				return false
			}
			if len(events) == 0 {
				return true
			}
			for _, e := range events {
				if !write(sse.EventFrame(e)) {
					return false
				}
				cursor = e.Seq
			}
			if len(events) < 200 {
				return true
			}
		}
	}
	if !catchUp() {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case frame, ok := <-ch:
			if !ok {
				// 慢客户端缓冲已满：断开让客户端带游标重连补齐。
				return
			}
			if !s.canStream(r, sess) {
				return
			}
			// 只把通知当作“有新事件”的信号，事实仍从日志读取并校验游标。
			if bytes.Contains(frame, []byte(`"event_type":"stream.fatal"`)) {
				write(frame)
				return
			}
			if !catchUp() {
				return
			}
			if bytes.HasPrefix(frame, []byte("event: stream.delta\n")) && !write(frame) {
				return
			}
		case <-heartbeat.C:
			if !s.canStream(r, sess) {
				return
			}
			head, _, err := display.Head(r.Context(), id)
			if err == nil && head > cursor {
				if !catchUp() {
					return
				}
				continue
			}
			if !write(sse.Heartbeat()) {
				return
			}
		}
	}
}

// handleTimeline 返回规范展示对象、当前 Turn/Interaction 与水位（历史首屏）。
func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.readableSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionRead, store.AuditEventSession, nil) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	display, ok := s.chat.(chatDisplay)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("chat display store unavailable"))
		return
	}
	if migrator, ok := s.chat.(chatMigrator); ok {
		if err := migrator.EnsureChatDisplay(r.Context(), id); err != nil {
			slog.Warn("sessionapi: 旧会话展示转换失败", "session", id, "error", err)
		}
	}
	limit := 30
	if raw := r.URL.Query().Get("turn_limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 100 {
			writeError(w, http.StatusBadRequest, fmt.Errorf("turn_limit must be 1..100"))
			return
		}
		limit = n
	}
	snap, err := display.Snapshot(r.Context(), id, limit, r.URL.Query().Get("turn_id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// requestedCursor 解析 ?after= 与 Last-Event-ID；两者同时出现且不一致时 400。
func requestedCursor(r *http.Request, sessionID string) (uint64, bool, error) {
	after := strings.TrimSpace(r.URL.Query().Get("after"))
	lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if after != "" && lastID != "" && after != lastID {
		return 0, false, fmt.Errorf("after and Last-Event-ID conflict")
	}
	raw := after
	if raw == "" {
		raw = lastID
	}
	if raw == "" {
		return 0, false, nil
	}
	if sid, seq, ok := sse.ParseSSEID(raw); ok {
		if sid != sessionID {
			return 0, false, fmt.Errorf("cursor belongs to another session")
		}
		return seq, true, nil
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid cursor")
	}
	return n, true, nil
}

// writeUpgradeRequired 拒绝旧 Chat 流契约客户端（426 + 升级提示）。
func writeUpgradeRequired(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUpgradeRequired)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":            "chat stream protocol v2 required",
		"code":             "UPGRADE_REQUIRED",
		"protocol_version": sse.ProtocolVersion,
		"upgrade":          "refresh the web client; old event streams are no longer served",
	})
}

// handleSendMessage 发起一轮 Chat 并把事件广播到会话的 SSE 客户端。
func (s *Server) canStream(r *http.Request, sess *session.Session) bool {
	principal, ok := principalFrom(r)
	if !ok {
		return false
	}
	if principal.recheck != nil {
		user, role, err := principal.recheck(r.Context())
		if err != nil || user == nil || role == nil {
			return false
		}
		principal.User = user
		principal.Role = role
	}
	if s.platform != nil {
		if _, err := sess.PlatformMode(); err != nil {
			return false
		}
	}
	return s.platform == nil || principal.canReadAllSessions() || sess.UserID == principal.User.ID && s.covered(r.Context(), sess, principal.User.ID)
}
func (s *Server) handleChatModels(w http.ResponseWriter, r *http.Request) {
	catalog, ok := s.chat.(interface {
		ChatModels(context.Context) ([]config.ChatModel, error)
	})
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "模型目录未接入"})
		return
	}
	models, err := catalog.ChatModels(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "暂时无法获取AI 助手模型"})
		return
	}
	writeJSON(w, http.StatusOK, models)
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Mode      session.Mode `json:"mode"`
		ClusterID string       `json:"clusterId"`
		Query     string       `json:"query"`
		ModelID   string       `json:"modelId"`
		// Skills 用户显式 @ 指定的 Skill 名称（P3.8.4），由 service 层强校验。
		Skills []string `json:"skills"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(body.ModelID) > 256 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("modelId is too long"))
		return
	}
	body.Query = security.NewRedactor().Redact(body.Query)
	if body.Query == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("query must not be empty"))
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idemKey) > 128 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("Idempotency-Key is too long"))
		return
	}
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if body.Mode != "" && body.Mode != sess.Mode || body.ClusterID != "" && body.ClusterID != sess.Cluster {
		writeError(w, http.StatusConflict, fmt.Errorf("session mode or target is immutable"))
		return
	}
	caller, ok := principalFrom(r)
	if !ok || caller.User == nil || sess.UserID != caller.User.ID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only the session owner can perform this action"})
		return
	}
	// Visibility changes after this in-memory copy are rechecked from the store
	// before any accepted response and by the reservation transaction.
	sess.PendingFirstTurn = false

	turnID := "turn_" + rand.Text()
	req := service.TurnReservationRequest{
		SessionID: id, TurnID: turnID, UserID: caller.User.ID,
		Query: body.Query, ModelID: body.ModelID, Skills: body.Skills,
		IdempotencyKey: idemKey,
	}
	if s.runtimeCancel != nil {
		req.QueueRuntime = true
		if idemKey == "" {
			idemKey = "runtime-" + rand.Text()
			req.IdempotencyKey = idemKey
		}
	}
	_, hasLookup := s.chat.(turnIdempotencyLookup)
	_, hasReserve := s.chat.(turnReserver)
	persistent := idemKey != "" && hasLookup && hasReserve
	if req.QueueRuntime && !persistent {
		writeError(w, http.StatusServiceUnavailable, errIdempotencyUnavailable)
		return
	}
	if idemKey != "" && hasLookup && !hasReserve {
		writeError(w, http.StatusServiceUnavailable, errIdempotencyUnavailable)
		return
	}
	if persistent {
		lookup := s.chat.(turnIdempotencyLookup)
		hit, err := lookup.LookupTurnIdempotency(r.Context(), req)
		if err != nil {
			writeSendIdempotencyError(w, err)
			return
		}
		if hit != nil && hit.Duplicate {
			if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
				writeSessionAccessError(w, err)
				return
			}
			writeSendDuplicate(w, hit)
			return
		}
	} else if idemKey != "" {
		s.mu.Lock()
		entry, err := s.fallbackSendDuplicateLocked(req)
		s.mu.Unlock()
		if err != nil {
			writeSendIdempotencyError(w, err)
			return
		}
		if entry != nil {
			if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
				writeSessionAccessError(w, err)
				return
			}
			writeSendFallbackDuplicate(w, id, entry)
			return
		}
	}

	var bound *service.BoundRun
	if s.platform != nil && sess.Mode != session.ModeGeneral {
		var c authz.Coverage
		if json.Unmarshal(sess.Coverage, &c) != nil || c.ClusterID != sess.Cluster {
			writeError(w, 403, session.ErrForbidden)
			return
		}
		verifyActor := func(ctx context.Context) error {
			u, role, e := caller.recheck(ctx)
			if e != nil || u == nil || role == nil || u.ID != caller.User.ID {
				return session.ErrForbidden
			}
			return nil
		}
		if req.QueueRuntime {
			err = s.platform.CheckCoverage(r.Context(), caller.User.ID, c, verifyActor)
		} else {
			bound, err = s.platform.Bind(r.Context(), caller.User.ID, c, verifyActor)
		}
		if err != nil {
			writeError(w, 403, session.ErrForbidden)
			return
		}
	}
	handedOff := false
	defer func() {
		if bound != nil && !handedOff {
			bound.Close()
		}
	}()

	var accessScope *tools.AccessScope
	if s.scope != nil && sess.Mode != session.ModeGeneral {
		resolved, err := s.scope(r.Context(), caller.User, caller.Role)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if resolved == nil {
			writeError(w, 403, session.ErrForbidden)
			return
		}
		accessScope = resolved
		accessScope.Refresh = func(ctx context.Context) (*tools.AccessScope, error) {
			u, role, err := caller.recheck(ctx)
			if err != nil || u == nil || role == nil {
				return nil, session.ErrForbidden
			}
			return s.scope(ctx, u, role)
		}
	}
	var kubePath string
	var check func(*http.Request) error
	var targetCheck func(context.Context) error
	if bound != nil {
		targetCheck = func(ctx context.Context) error {
			_, e := bound.Access(ctx)
			return e
		}
		refresh := func(ctx context.Context) (*tools.AccessScope, error) {
			a, e := bound.Access(ctx)
			if e != nil {
				return nil, e
			}
			_, role, err := caller.recheck(ctx)
			if err != nil || role == nil {
				return nil, session.ErrForbidden
			}
			return &tools.AccessScope{Policy: a, ClusterID: a.ClusterID, ExternalMCP: permission.HasPermission(role.Permissions, "*")}, nil
		}
		accessScope = &tools.AccessScope{Policy: &authz.EffectiveAccess{ClusterID: sess.Cluster}, ClusterID: sess.Cluster, Refresh: refresh}
		if fresh, e := refresh(r.Context()); e == nil {
			accessScope.Policy = fresh.Policy
			accessScope.ExternalMCP = fresh.ExternalMCP
		}
		kubePath = bound.Path
		check = bound.CheckRequest
	}
	var confirm service.Confirmation
	if s.platform != nil && sess.Mode != session.ModeGeneral {
		confirm = func(ctx context.Context, data sse.Interaction) (string, <-chan string, func(), error) {
			if s.audit == nil {
				return "", nil, nil, fmt.Errorf("audit unavailable")
			}
			operation := audit.OperationFrom(ctx)
			workerSpec, err := executionworker.FreezeChatExecution(ctx, store.ExecutionSpec{
				ExecutionID: "exec_" + rand.Text(), SessionID: id, ActorID: caller.User.ID,
				ToolCallID: data.ToolCallID, ApprovalID: data.InteractionID,
				CredentialVersion: bound.CredentialVersion, Target: sess.Cluster,
			}, data.Command)
			if err != nil {
				return "", nil, nil, err
			}
			key, ch, done := s.installConfirmation(id, data.InteractionID, operation, workerSpec, data.Command)
			raw, _ := json.Marshal(data)
			payload, _ := json.Marshal(map[string]any{"planSHA256": fmt.Sprintf("%x", sha256.Sum256(raw)), "sessionVersion": caller.User.SessionVersion, "credentialVersion": bound.CredentialVersion, "expiresAt": time.Now().UTC().Add(5 * time.Minute), "target": data.Target})
			event := store.AuditEvent{Action: "approval.request", EventType: store.AuditEventApproval, SessionID: id, TurnID: operation.TurnID, StepID: operation.StepID, UserID: caller.User.ID, ClusterID: sess.Cluster, ApprovalID: key, Payload: string(payload), Operation: data.Operation, Risk: data.Risk, Status: "pending"}
			if data.Target != nil {
				event.ResourceKind, event.ResourceName = data.Target.Kind, data.Target.Name
				if data.Target.Namespace != "" && event.ResourceName != "" {
					event.ResourceName = data.Target.Namespace + "/" + event.ResourceName
				}
			}
			if e := s.audit(ctx, event); e != nil {
				done()
				return "", nil, nil, e
			}
			return key, ch, done, nil
		}
	}
	var coverageSnapshot func() []byte
	if bound != nil {
		coverageSnapshot = bound.CoverageSnapshot
	}
	approvalContext := ""
	if bound != nil {
		approvalContext = fmt.Sprintf("%x", sha256.Sum256([]byte(bound.CredentialVersion+":"+bearerToken(r))))
	}

	var (
		respond     chan string
		cancelChat  context.CancelFunc
		reservation *service.TurnReservation
		fallbackKey string
	)
	s.mu.Lock()
	if persistent {
		lookup := s.chat.(turnIdempotencyLookup)
		hit, lerr := lookup.LookupTurnIdempotency(r.Context(), req)
		if lerr != nil {
			s.mu.Unlock()
			writeSendIdempotencyError(w, lerr)
			return
		}
		if hit != nil && hit.Duplicate {
			s.mu.Unlock()
			if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
				writeSessionAccessError(w, err)
				return
			}
			writeSendDuplicate(w, hit)
			return
		}
	} else if idemKey != "" {
		entry, lerr := s.fallbackSendDuplicateLocked(req)
		if lerr != nil {
			s.mu.Unlock()
			writeSendIdempotencyError(w, lerr)
			return
		}
		if entry != nil {
			s.mu.Unlock()
			if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
				writeSessionAccessError(w, err)
				return
			}
			writeSendFallbackDuplicate(w, id, entry)
			return
		}
	}
	if _, running := s.pending[id]; running || s.branching[id] {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, fmt.Errorf("a chat is already running for this session"))
		return
	}
	if persistent {
		reserver := s.chat.(turnReserver)
		res, rerr := reserver.ReserveTurn(r.Context(), req)
		if rerr != nil {
			s.mu.Unlock()
			writeSendIdempotencyError(w, rerr)
			return
		}
		if res.Duplicate {
			s.mu.Unlock()
			if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
				writeSessionAccessError(w, err)
				return
			}
			writeSendDuplicate(w, res)
			return
		}
		reservation = res
	}
	if req.QueueRuntime {
		s.mu.Unlock()
		if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
			writeSessionAccessError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"sessionId": id, "turnId": turnID, "status": reservation.Status, "protocolVersion": sse.ProtocolVersion,
		})
		return
	}
	respond = make(chan string, 1)
	chatCtx, cancelChat := context.WithCancel(context.Background())
	if bound != nil {
		go bound.Watch(chatCtx, cancelChat)
	}
	s.pending[id] = respond
	s.runs[id] = cancelChat
	if idemKey != "" && !persistent {
		fallbackKey = idempotencyScopeKey(caller.User.ID, store.IdempotencyOperationSendMessage, idemKey)
		s.idempotency[fallbackKey] = idempotencyEntry{
			fingerprint: fallbackIdempotencyFingerprint(caller.User.ID, store.IdempotencyOperationSendMessage, sendRequestFingerprint(req)),
			sessionID:   id, turnID: turnID, status: session.TurnPending,
			expires: time.Now().Add(idempotencyTTL),
		}
	}
	s.mu.Unlock()

	// Visibility can change while the reservation transaction runs; recheck
	// before handing the accepted turn to the runner and returning 202.
	if err := s.checkSendVisibility(r, id, caller.User.ID); err != nil {
		cancelChat()
		s.mu.Lock()
		delete(s.pending, id)
		delete(s.runs, id)
		if fallbackKey != "" {
			delete(s.idempotency, fallbackKey)
		}
		s.mu.Unlock()
		if reservation != nil && !reservation.Duplicate {
			if interrupter, ok := s.chat.(runInterrupter); ok {
				abortCtx, cancelAbort := context.WithTimeout(context.Background(), 15*time.Second)
				_ = interrupter.InterruptRun(abortCtx, id)
				cancelAbort()
			}
		}
		writeSessionAccessError(w, err)
		return
	}

	events, err := s.chat.Chat(chatCtx, service.ChatRequest{
		ApprovalContext: approvalContext, CoverageSnapshot: coverageSnapshot,
		Confirmation: confirm, Ask: s.askQuestion, KubeconfigPath: kubePath,
		RequestCheck: check, TargetCheck: targetCheck,
		SessionID:         id,
		TurnID:            turnID,
		PreRegisteredTurn: reservation != nil && !reservation.Duplicate,
		Query:             body.Query,
		ModelID:           body.ModelID,
		UserID:            caller.User.ID,
		AllowAnySession:   caller.canManageAllSessions(),
		AccessScope:       accessScope,
		Skills:            body.Skills,
	}, respond)
	if err != nil {
		cancelChat()
		s.mu.Lock()
		delete(s.pending, id)
		delete(s.runs, id)
		if fallbackKey != "" {
			delete(s.idempotency, fallbackKey)
		}
		s.mu.Unlock()
		if reservation != nil && !reservation.Duplicate {
			if interrupter, ok := s.chat.(runInterrupter); ok {
				abortCtx, cancelAbort := context.WithTimeout(context.Background(), 15*time.Second)
				_ = interrupter.InterruptRun(abortCtx, id)
				cancelAbort()
			}
		}
		if errors.Is(err, service.ErrChatModelUnavailable) {
			writeError(w, http.StatusConflict, err)
			return
		}
		if errors.Is(err, settings.ErrModelNotConfigured) {
			// 模型未配置是配置态问题，不是服务端故障：409 + 原提示，前端据此引导去
			// 配置中心「模型」分组，而不是报 500 让用户以为后端坏了（P6.1）。
			writeError(w, http.StatusConflict, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// admin 代他人发起对话是平台管理员例外能力（PRD §18），以该 admin 为操作者留痕；
	// 只记身份，不记 query 内容。
	s.recordCrossUserAction(r, sess, actionAdminSessionMessage, store.AuditEventSession, nil)
	b := s.broadcaster(id)
	handedOff = true
	go func() {
		if bound != nil {
			defer bound.Close()
		}
		defer cancelChat()
		defer func() {
			s.mu.Lock()
			delete(s.pending, id)
			delete(s.runs, id)
			s.mu.Unlock()
		}()
		for ev := range events {
			raw, err := json.Marshal(ev)
			if err != nil {
				slog.Warn("sessionapi: 事件序列化失败", "error", err)
				continue
			}
			b.broadcast(raw)
		}
	}()
	status := session.TurnPending
	if reservation != nil {
		status = reservation.Status
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"sessionId": id, "turnId": turnID, "status": status, "protocolVersion": sse.ProtocolVersion,
	})
}

// handleCancel 取消当前会话正在执行的 Chat 运行。
func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	s.mu.Lock()
	cancel, ok := s.runs[id]
	s.mu.Unlock()
	remote := !ok && s.runtimeCancel != nil
	if !ok && !remote {
		writeError(w, http.StatusConflict, fmt.Errorf("no active run for session %s", id))
		return
	}
	if !s.recordCrossUserAction(r, sess, actionAdminSessionCancel, store.AuditEventSession, nil) {
		writeError(w, 503, fmt.Errorf("audit unavailable"))
		return
	}
	if remote {
		if err := s.runtimeCancel(r.Context(), id, sess.UserID); err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrRunClaimConflict) {
				writeError(w, http.StatusConflict, fmt.Errorf("no active run for session %s", id))
				return
			}
			writeError(w, http.StatusServiceUnavailable, err)
			return
		}
	} else {
		cancel()
	}
	writeJSON(w, http.StatusOK, map[string]string{"sessionId": id})
}

// handleApprove 把审批选择回传给当前 Chat 的 respond 通道。
func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	s.approvalMu.Lock()
	defer s.approvalMu.Unlock()
	id := r.PathValue("id")
	var body struct {
		ApprovalID       string `json:"approvalId"`
		InteractionID    string `json:"interactionId"`
		Choice           string `json:"choice"`
		ExpectedRevision uint64 `json:"expectedRevision"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if body.ApprovalID == "" {
		body.ApprovalID = body.InteractionID
	}
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	if sess.Mode == session.ModeGeneral {
		writeSessionAccessError(w, session.ErrForbidden)
		return
	}
	caller, _ := principalFrom(r)
	if caller.User == nil || sess.UserID != caller.User.ID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only the session owner can perform this action"})
		return
	}
	s.mu.Lock()
	respond, ok := s.pending[id]
	var operation audit.Operation
	var workerSpec *store.ExecutionSpec
	var approvedCommand string
	if s.platform != nil {
		ticket, exists := s.tickets[id]
		ok = ok && exists && body.ApprovalID == ticket.id && time.Now().Before(ticket.expires)
		if ok {
			respond = ticket.reply
			operation = ticket.operation
			workerSpec = ticket.workerSpec
			approvedCommand = ticket.command
		}
	}
	s.mu.Unlock()
	if !ok && s.runtimeDecide != nil && strings.HasPrefix(body.ApprovalID, "approval-") {
		event := store.AuditEvent{Action: "approval.answer.attempt", EventType: store.AuditEventApproval, SessionID: id,
			ClusterID: sess.Cluster, UserID: caller.User.ID, ApprovalID: body.ApprovalID, Status: "pending"}
		if s.audit == nil || s.audit(r.Context(), event) != nil {
			writeError(w, 503, fmt.Errorf("audit unavailable"))
			return
		}
		if err := s.runtimeDecide(r.Context(), id, caller.User.ID, body.ApprovalID, body.Choice, body.ExpectedRevision); err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, store.ErrApprovalConflict) {
				status = http.StatusConflict
			}
			writeError(w, status, fmt.Errorf("approval decision was not accepted"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"sessionId": id})
		return
	}
	if !ok {
		writeError(w, http.StatusConflict, fmt.Errorf("no pending approval for session %s", id))
		return
	}
	var answerEvent store.AuditEvent
	if s.platform != nil {
		decision := "confirmed"
		if body.Choice == "no" {
			decision = "rejected"
		}
		answerEvent = store.AuditEvent{Action: "approval.answer.attempt", EventType: store.AuditEventApproval, SessionID: id, TurnID: operation.TurnID, StepID: operation.StepID, ClusterID: sess.Cluster, UserID: caller.User.ID, ApprovalID: body.ApprovalID, Decision: decision, Status: "pending"}
		if s.audit == nil || s.audit(r.Context(), answerEvent) != nil {
			writeError(w, 503, fmt.Errorf("audit unavailable"))
			return
		}
	}
	if committer, exists := s.chat.(interface {
		CommitApproval(context.Context, string, string, string, uint64) error
	}); exists {
		if err := committer.CommitApproval(service.WithChatWorkerSpec(r.Context(), workerSpec, approvedCommand), id, body.ApprovalID, body.Choice, body.ExpectedRevision); err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, store.ErrChatHeadConflict) {
				status = http.StatusConflict
			}
			writeError(w, status, fmt.Errorf("approval decision was not accepted"))
			return
		}
	}
	select {
	case respond <- body.Choice:
		if s.platform != nil {
			answerEvent.Action, answerEvent.Status = "approval.answer", "success"
			auditCtx, cancelAudit := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
			defer cancelAudit()
			if err := s.audit(auditCtx, answerEvent); err != nil {
				slog.Warn("approval outcome audit failed", "approval_id", body.ApprovalID, "error", err)
			}
		}
		s.mu.Lock()
		if ticket, exists := s.tickets[id]; exists && ticket.id == body.ApprovalID {
			delete(s.tickets, id)
		}
		s.mu.Unlock()
		// 不回显 choice：Secret 值经此通道提交，响应体必须原样返回会话 id。
		// 同理，跨用户审批审计只记身份，绝不记 choice 值。
		s.recordCrossUserAction(r, sess, actionAdminSessionApprove, store.AuditEventApproval, nil)
		writeJSON(w, http.StatusOK, map[string]string{"sessionId": id})
	default:
		writeError(w, http.StatusConflict, fmt.Errorf("approval already answered"))
	}
}

func (s *Server) newConfirmation(sessionID, interactionID string, operations ...audit.Operation) (string, <-chan string, func()) {
	var operation audit.Operation
	if len(operations) != 0 {
		operation = operations[0]
	}
	return s.installConfirmation(sessionID, interactionID, operation, nil, "")
}

func (s *Server) installConfirmation(sessionID, interactionID string, operation audit.Operation, workerSpec *store.ExecutionSpec, command string) (string, <-chan string, func()) {
	id := interactionID
	if id == "" {
		id = rand.Text()
	}
	ticket := confirmationTicket{id: id, expires: time.Now().Add(5 * time.Minute), reply: make(chan string, 1), operation: operation, workerSpec: workerSpec, command: command}
	s.mu.Lock()
	s.tickets[sessionID] = ticket
	s.mu.Unlock()
	return ticket.id, ticket.reply, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.tickets[sessionID].id == ticket.id {
			delete(s.tickets, sessionID)
		}
	}
}
func (s *Server) broadcaster(id string) *Broadcaster {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.broadcasters[id]; ok {
		return b
	}
	b := newBroadcaster()
	s.broadcasters[id] = b
	return b
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
