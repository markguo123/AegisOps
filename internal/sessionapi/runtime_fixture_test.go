package sessionapi

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// runtimeFixture simulates the remote queue consumer for HTTP presentation
// tests. No production API can call Chat; real mTLS Runtime coverage is in
// controlapi/TestGeneralAgentRuntimeSQLite and the existing Worker fixtures.
type runtimeFixture struct {
	chatService
	mu       sync.Mutex
	active   map[string]*fixtureRun
	accepted map[string]service.TurnReservation
	material map[string]string
}
type fixtureRun struct {
	cancel context.CancelFunc
	reply  chan string
}

func withRuntimeFixture(s *Server) *Server {
	f := &runtimeFixture{chatService: s.chat, active: map[string]*fixtureRun{}, accepted: map[string]service.TurnReservation{}, material: map[string]string{}}
	s.chat = f
	s.WithChatRuntime(f.cancel).WithRuntimeApprovals(f.decide)
	if s.audit == nil {
		s.WithAudit(func(context.Context, store.AuditEvent) error { return nil })
	}
	return s
}
func fixtureKey(r service.TurnReservationRequest) string { return r.UserID + "/" + r.IdempotencyKey }
func fixtureMaterial(r service.TurnReservationRequest) string {
	b, _ := json.Marshal([]any{r.SessionID, r.Query, r.ModelID, r.Skills})
	return string(b)
}
func (f *runtimeFixture) LookupTurnIdempotency(ctx context.Context, r service.TurnReservationRequest) (*service.TurnReservation, error) {
	if backend, ok := f.chatService.(turnIdempotencyLookup); ok {
		return backend.LookupTurnIdempotency(ctx, r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.accepted[fixtureKey(r)]
	if !ok {
		return nil, nil
	}
	if f.material[fixtureKey(r)] != fixtureMaterial(r) {
		return nil, store.ErrIdempotencyConflict
	}
	v.Duplicate = true
	return &v, nil
}
func (f *runtimeFixture) ReserveTurn(ctx context.Context, r service.TurnReservationRequest) (*service.TurnReservation, error) {
	if !r.QueueRuntime {
		return nil, errors.New("HTTP did not queue Runtime work")
	}
	if hit, err := f.LookupTurnIdempotency(ctx, r); err != nil || hit != nil {
		return hit, err
	}
	f.mu.Lock()
	if f.active[r.SessionID] != nil {
		f.mu.Unlock()
		return nil, store.ErrActiveRunConflict
	}
	runCtx, cancel := context.WithCancel(context.Background())
	run := &fixtureRun{cancel: cancel, reply: make(chan string, 1)}
	f.active[r.SessionID] = run
	f.mu.Unlock()
	cleanup := func() { cancel(); f.mu.Lock(); delete(f.active, r.SessionID); f.mu.Unlock() }
	res := &service.TurnReservation{SessionID: r.SessionID, TurnID: r.TurnID, Status: session.TurnPending}
	preregistered := false
	if backend, ok := f.chatService.(turnReserver); ok {
		local := r
		local.QueueRuntime = false
		v, err := backend.ReserveTurn(ctx, local)
		if err != nil {
			cleanup()
			return nil, err
		}
		res = v
		preregistered = true
	}
	engine, ok := f.chatService.(interface {
		Chat(context.Context, service.ChatRequest, <-chan string) (<-chan service.ChatEvent, error)
	})
	if !ok {
		cleanup()
		return nil, errors.New("fixture has no remote engine")
	}
	events, err := engine.Chat(runCtx, service.ChatRequest{SessionID: r.SessionID, TurnID: r.TurnID, UserID: r.UserID, Query: r.Query, ModelID: r.ModelID, Skills: r.Skills, PreRegisteredTurn: preregistered}, run.reply)
	if err != nil {
		cleanup()
		return nil, err
	}
	f.mu.Lock()
	f.accepted[fixtureKey(r)] = *res
	f.material[fixtureKey(r)] = fixtureMaterial(r)
	f.mu.Unlock()
	go func() {
		defer cleanup()
		for range events {
		}
		f.mu.Lock()
		v := f.accepted[fixtureKey(r)]
		v.Status = session.TurnDone
		f.accepted[fixtureKey(r)] = v
		f.mu.Unlock()
	}()
	return res, nil
}
func (f *runtimeFixture) cancel(_ context.Context, id, actor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := f.active[id]
	if run == nil {
		return store.ErrNotFound
	}
	run.cancel()
	delete(f.active, id)
	return nil
}
func (f *runtimeFixture) decide(_ context.Context, id, actor, approval, choice string, revision uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := f.active[id]
	if run == nil || approval != "approval-test" {
		return store.ErrApprovalConflict
	}
	select {
	case run.reply <- choice:
		return nil
	default:
		return store.ErrApprovalConflict
	}
}
func (f *runtimeFixture) Snapshot(ctx context.Context, id string, n int, target ...string) (sse.Snapshot, error) {
	return f.chatService.(chatDisplay).Snapshot(ctx, id, n, target...)
}
func (f *runtimeFixture) EventsAfter(ctx context.Context, id string, c uint64, n int) ([]sse.Event, error) {
	return f.chatService.(chatDisplay).EventsAfter(ctx, id, c, n)
}
func (f *runtimeFixture) Head(ctx context.Context, id string) (uint64, uint64, error) {
	return f.chatService.(chatDisplay).Head(ctx, id)
}
func (f *runtimeFixture) SessionTokenUsage(ctx context.Context, id string) (session.TokenUsage, error) {
	if b, ok := f.chatService.(service.SessionTokenizer); ok {
		return b.SessionTokenUsage(ctx, id)
	}
	return session.TokenUsage{}, nil
}
func (f *runtimeFixture) LookupCreateSessionIdempotency(ctx context.Context, r service.SessionCreateRequest) (*session.Session, error) {
	return f.chatService.(sessionIdempotentLookup).LookupCreateSessionIdempotency(ctx, r)
}
func (f *runtimeFixture) CreateSessionIdempotent(ctx context.Context, r service.SessionCreateRequest) (*session.Session, bool, error) {
	return f.chatService.(sessionIdempotentCreator).CreateSessionIdempotent(ctx, r)
}
func (f *runtimeFixture) NewGeneralSession(id, owner, model string) (*session.Session, error) {
	return f.chatService.(interface {
		NewGeneralSession(string, string, string) (*session.Session, error)
	}).NewGeneralSession(id, owner, model)
}
func (f *runtimeFixture) BranchSession(ctx context.Context, s *session.Session, t, id string, check func() error) error {
	return f.chatService.(interface {
		BranchSession(context.Context, *session.Session, string, string, func() error) error
	}).BranchSession(ctx, s, t, id, check)
}
