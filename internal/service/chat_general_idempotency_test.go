package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/scanner"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type recordingLLM struct {
	mu        sync.Mutex
	responses []*llm.ChatResponse
	requests  []llm.ChatRequest
	idx       int
}

func (r *recordingLLM) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req)
	if r.idx >= len(r.responses) {
		return &llm.ChatResponse{Content: "done"}, nil
	}
	resp := r.responses[r.idx]
	r.idx++
	return resp, nil
}

func (r *recordingLLM) requestSnapshot() []llm.ChatRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]llm.ChatRequest(nil), r.requests...)
}

func newGeneralTestService(t *testing.T, fl llm.LLMClient) (*chatService, store.Store) {
	t.Helper()
	return newGeneralTestServiceWithStore(t, fl, persistTestStore(t))
}

func newGeneralTestServiceWithStore(t *testing.T, fl llm.LLMClient, st store.Store) (*chatService, store.Store) {
	t.Helper()
	cfg := loadChatTestConfig(t)
	cfg.Agent.SessionDir = t.TempDir()
	cfg.Agent.AuditDir = t.TempDir()
	failReader := func() (scanner.Reader, error) {
		t.Error("general chat constructed a cluster reader")
		return nil, errors.New("reader unavailable")
	}
	failWriter := func() (tools.WriteRunner, error) {
		t.Error("general chat constructed a cluster executor")
		return nil, errors.New("executor unavailable")
	}
	failScan := func() tools.ScanRunner {
		t.Error("general chat constructed a scanner")
		return nil
	}
	svc := NewChatWithStore(cfg, failReader,
		func(llm.Options) llm.LLMClient { return fl },
		failScan, failWriter, st)
	return svc.(*chatService), st
}

func TestGeneralChatZeroGrantDurableLifecycle(t *testing.T) {
	ctx := context.Background()
	fl := &recordingLLM{responses: []*llm.ChatResponse{
		{ToolCalls: []llm.ToolCall{{ID: "forged", Name: "kubectl", Arguments: json.RawMessage(`{"command":"get pods"}`)}}},
		{Content: "这是尚未部署的 Deployment 与 Service 草稿。"},
	}}
	svc, st := newGeneralTestService(t, fl)

	created, duplicate, err := svc.CreateSessionIdempotent(ctx, SessionCreateRequest{
		UserID: "u", Mode: session.ModeGeneral, Model: "qwen-plus", IdempotencyKey: "draft-1",
	})
	if err != nil || duplicate || created.ID == "" || !created.PendingFirstTurn {
		t.Fatalf("create general = %+v duplicate=%v err=%v", created, duplicate, err)
	}
	again, duplicate, err := svc.CreateSessionIdempotent(ctx, SessionCreateRequest{
		ID: "other-id", UserID: "u", Mode: session.ModeGeneral, Model: "qwen-plus", IdempotencyKey: "draft-1",
	})
	if err != nil || !duplicate || again.ID != created.ID {
		t.Fatalf("duplicate create = %+v duplicate=%v err=%v", again, duplicate, err)
	}
	if _, err := st.Sessions().Get(ctx, "other-id"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("duplicate create created another session: %v", err)
	}
	clusterCoverage := []byte(`{"version":1,"clusterId":"c","targets":[{"clusterId":"c","actions":["read"]}]}`)
	if _, _, err := svc.CreateSessionIdempotent(ctx, SessionCreateRequest{
		UserID: "u", Mode: session.ModeCluster, Cluster: "c", Coverage: clusterCoverage, IdempotencyKey: "draft-1",
	}); !errors.Is(err, store.ErrIdempotencyConflict) {
		t.Fatalf("same key different mode/target = %v", err)
	}

	req := TurnReservationRequest{
		SessionID: created.ID, TurnID: "turn-first", UserID: "u",
		Query: "请帮我写 Deployment 和 Service", ModelID: "", IdempotencyKey: "draft-1",
	}
	lookup, err := svc.LookupTurnIdempotency(ctx, req)
	if err != nil || lookup != nil {
		t.Fatalf("lookup before reserve = %+v, %v", lookup, err)
	}
	reserved, err := svc.ReserveTurn(ctx, req)
	if err != nil || reserved.Duplicate || reserved.TurnID != "turn-first" || reserved.Status != session.TurnPending {
		t.Fatalf("reserve = %+v, %v", reserved, err)
	}
	if len(fl.requestSnapshot()) != 0 {
		t.Fatal("model called before reservation committed")
	}
	stored, err := st.Sessions().Get(ctx, created.ID)
	if err != nil || stored.PendingFirstTurn || len(stored.Messages) != 1 || stored.Messages[0].Content != req.Query {
		t.Fatalf("reserved session = %+v, %v", stored, err)
	}
	turns, err := st.Turns().ListBySession(ctx, created.ID)
	if err != nil || len(turns) != 1 || turns[0].ID != "turn-first" || turns[0].Status != session.TurnPending {
		t.Fatalf("reserved turn = %+v, %v", turns, err)
	}
	snap, err := svc.Snapshot(ctx, created.ID, 30)
	if err != nil || len(snap.Turns) != 1 || snap.Turns[0].Input != req.Query || snap.Turns[0].Status != sse.TurnPending {
		t.Fatalf("reserved snapshot = %+v, %v", snap, err)
	}

	dupReq := req
	dupReq.TurnID = "turn-dup"
	dupRes, err := svc.ReserveTurn(ctx, dupReq)
	if err != nil || !dupRes.Duplicate || dupRes.TurnID != "turn-first" || dupRes.Status != session.TurnPending {
		t.Fatalf("duplicate reserve = %+v, %v", dupRes, err)
	}
	if turns, _ := st.Turns().ListBySession(ctx, created.ID); len(turns) != 1 {
		t.Fatalf("duplicate reserve created turns: %+v", turns)
	}

	events, err := svc.Chat(ctx, ChatRequest{
		SessionID: created.ID, TurnID: reserved.TurnID, PreRegisteredTurn: true,
		UserID: "u", Query: req.Query,
	}, make(chan string, 1))
	if err != nil {
		t.Fatal(err)
	}
	answer := ""
	for ev := range events {
		if ev.Type == ChatEventAnswer {
			answer = ev.Text
		}
		if ev.Type == ChatEventError {
			t.Fatalf("general chat emitted error: %s", ev.Text)
		}
	}
	if !strings.Contains(answer, "尚未部署") {
		t.Fatalf("answer = %q", answer)
	}
	requests := fl.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want 2", len(requests))
	}
	systemPrompt := requests[0].Messages[0].Content
	if !strings.Contains(systemPrompt, "通用对话") || strings.Contains(systemPrompt, "get_secret_value") || strings.Contains(systemPrompt, "kubectl") {
		t.Fatalf("general prompt leaked cluster tool guidance: %s", systemPrompt)
	}
	userInputs := 0
	for _, msg := range requests[1].Messages {
		if msg.Role == "user" && msg.Content == req.Query {
			userInputs++
		}
	}
	if userInputs != 1 {
		t.Fatalf("reserved user message duplicated in model history: %d", userInputs)
	}

	turns, err = st.Turns().ListBySession(ctx, created.ID)
	if err != nil || len(turns) != 1 || turns[0].Status != session.TurnDone || turns[0].Output != answer {
		t.Fatalf("final turns = %+v, %v", turns, err)
	}
	snap, err = svc.Snapshot(ctx, created.ID, 30)
	if err != nil || len(snap.Turns) != 1 || snap.Turns[0].Status != sse.TurnDone {
		t.Fatalf("final snapshot = %+v, %v", snap, err)
	}
	hasFinal := false
	for _, item := range snap.Items {
		if item.Message != nil && item.Message.Purpose == sse.PurposeFinal && strings.Contains(item.Message.Text(), "尚未部署") {
			hasFinal = true
		}
	}
	if !hasFinal {
		t.Fatalf("final snapshot missing answer: %+v", snap.Items)
	}
	stored, err = st.Sessions().Get(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	userMessages := 0
	for _, msg := range stored.Messages {
		if msg.Role == "user" && msg.Content == req.Query {
			userMessages++
		}
	}
	if userMessages != 1 || len(stored.Messages) < 2 {
		t.Fatalf("persisted messages contain duplicate input: %+v", stored.Messages)
	}
	lookup, err = svc.LookupTurnIdempotency(ctx, req)
	if err != nil || lookup == nil || !lookup.Duplicate || lookup.TurnID != "turn-first" || lookup.Status != session.TurnDone {
		t.Fatalf("lookup after done = %+v, %v", lookup, err)
	}
}

func TestGeneralRequestDraftUsesNoClusterOrSubmissionService(t *testing.T) {
	fl := &recordingLLM{responses: []*llm.ChatResponse{
		{ToolCalls: []llm.ToolCall{{ID: "local-draft", Name: "prepare_access_request", Arguments: json.RawMessage(`{"application":"payments"}`)}}},
		{Content: "已准备草稿，尚未提交，请在页面确认。"},
	}}
	svc, st := newGeneralTestService(t, fl)
	sess, err := svc.NewGeneralSession("request-draft-general", "u", "")
	if err != nil {
		t.Fatal(err)
	}
	events, err := svc.Chat(context.Background(), ChatRequest{SessionID: sess.ID, UserID: "u", Query: "请准备权限申请\n应用：payments"}, make(chan string, 1))
	if err != nil {
		t.Fatal(err)
	}
	for e := range events {
		if e.Type == ChatEventError {
			t.Fatal(e.Text)
		}
	}
	calls := fl.requestSnapshot()
	if len(calls) != 2 {
		t.Fatalf("model calls=%d", len(calls))
	}
	foundSchema, foundResult := false, false
	for _, spec := range calls[0].Tools {
		if spec.Name == "prepare_access_request" {
			foundSchema = true
		}
	}
	for _, msg := range calls[1].Messages {
		if msg.Role == "tool" && strings.Contains(msg.Content, "access_request_draft") && strings.Contains(msg.Content, "payments") {
			foundResult = true
		}
	}
	if !foundSchema || !foundResult {
		t.Fatalf("draft missing schema/result: %v %v", foundSchema, foundResult)
	}
	requests, err := st.AccessRequests().ListOwn(context.Background(), "u", 0, 20)
	if err != nil || len(requests) != 0 {
		t.Fatalf("model submitted an application: %v %v", requests, err)
	}
}

func TestClusterCreateIdempotencyAndTargetConflict(t *testing.T) {
	ctx := context.Background()
	svc, st := newGeneralTestService(t, &recordingLLM{})
	c1 := []byte(`{"version":1,"clusterId":"c1","targets":[{"clusterId":"c1","actions":["read"]}]}`)
	c2 := []byte(`{"version":1,"clusterId":"c2","targets":[{"clusterId":"c2","actions":["read"]}]}`)
	req := SessionCreateRequest{
		UserID: "u", Mode: session.ModeCluster, Cluster: "c1", Coverage: c1,
		Model: "qwen-plus", IdempotencyKey: "cluster-draft",
	}
	created, dup, err := svc.CreateSessionIdempotent(ctx, req)
	if err != nil || dup || created.Mode != session.ModeCluster || !created.PendingFirstTurn {
		t.Fatalf("create cluster = %+v dup=%v err=%v", created, dup, err)
	}
	again, dup, err := svc.CreateSessionIdempotent(ctx, req)
	if err != nil || !dup || again.ID != created.ID {
		t.Fatalf("duplicate cluster create = %+v dup=%v err=%v", again, dup, err)
	}
	diffCluster := req
	diffCluster.Cluster, diffCluster.Coverage = "c2", c2
	if _, _, err := svc.CreateSessionIdempotent(ctx, diffCluster); !errors.Is(err, store.ErrIdempotencyConflict) {
		t.Fatalf("changed cluster target = %v", err)
	}
	diffNamespace := req
	diffNamespace.Namespace = "other"
	if _, _, err := svc.CreateSessionIdempotent(ctx, diffNamespace); !errors.Is(err, store.ErrIdempotencyConflict) {
		t.Fatalf("changed namespace target = %v", err)
	}
	if err := st.Sessions().Delete(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreateSessionIdempotent(ctx, req); !errors.Is(err, store.ErrIdempotencyExpired) {
		t.Fatalf("late cluster create after delete = %v", err)
	}
}

func TestReservedTurnRecoveryDoesNotReplay(t *testing.T) {
	ctx := context.Background()
	firstLLM := &recordingLLM{}
	svc, st := newGeneralTestService(t, firstLLM)
	created, _, err := svc.CreateSessionIdempotent(ctx, SessionCreateRequest{
		UserID: "u", Mode: session.ModeGeneral, Model: "qwen-plus", IdempotencyKey: "draft-crash",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := TurnReservationRequest{
		SessionID: created.ID, TurnID: "turn-crash", UserID: "u",
		Query: "生成一个 ConfigMap", IdempotencyKey: "draft-crash",
	}
	if _, err := svc.ReserveTurn(ctx, req); err != nil {
		t.Fatal(err)
	}
	if len(firstLLM.requestSnapshot()) != 0 {
		t.Fatal("model ran before simulated crash")
	}

	secondLLM := &recordingLLM{}
	restarted, _ := newGeneralTestServiceWithStore(t, secondLLM, st)
	turn, err := st.Turns().Get(ctx, "turn-crash")
	if err != nil || turn.Status != session.TurnFailed || !strings.Contains(turn.Error, "PROCESS_INTERRUPTED") {
		t.Fatalf("recovered turn = %+v, %v", turn, err)
	}
	lookup, err := restarted.LookupTurnIdempotency(ctx, req)
	if err != nil || lookup == nil || !lookup.Duplicate || lookup.TurnID != "turn-crash" || lookup.Status != session.TurnFailed {
		t.Fatalf("lookup after restart = %+v, %v", lookup, err)
	}
	retry := req
	retry.TurnID = "turn-replay"
	res, err := restarted.ReserveTurn(ctx, retry)
	if err != nil || !res.Duplicate || res.TurnID != "turn-crash" || res.Status != session.TurnFailed {
		t.Fatalf("reserve after restart = %+v, %v", res, err)
	}
	if len(secondLLM.requestSnapshot()) != 0 {
		t.Fatal("interrupted turn was replayed to the model")
	}
	turns, err := st.Turns().ListBySession(ctx, created.ID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns after retry = %+v, %v", turns, err)
	}
	snap, err := restarted.Snapshot(ctx, created.ID, 30)
	if err != nil || len(snap.Turns) != 1 || snap.Turns[0].Status != sse.TurnFailed {
		t.Fatalf("recovered snapshot = %+v, %v", snap, err)
	}
}

func TestGeneralChatRejectsClusterCapabilities(t *testing.T) {
	ctx := context.Background()
	fl := &recordingLLM{}
	svc, _ := newGeneralTestService(t, fl)
	created, _, err := svc.CreateSessionIdempotent(ctx, SessionCreateRequest{
		UserID: "u", Mode: session.ModeGeneral, Model: "qwen-plus", IdempotencyKey: "draft-reject",
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []ChatRequest{
		{KubeconfigPath: "/tmp/kubeconfig"},
		{AccessScope: &tools.AccessScope{}},
		{Skills: []string{"k8s-mysql-troubleshoot"}},
		{ApprovalContext: "cluster-context"},
		{Confirmation: func(context.Context, sse.Interaction) (string, <-chan string, func(), error) {
			return "", nil, nil, nil
		}},
		{RequestCheck: func(*http.Request) error { return nil }},
		{TargetCheck: func(context.Context) error { return nil }},
		{CoverageSnapshot: func() []byte { return []byte(`{"version":1}`) }},
		{SkipPermissions: true},
		{UserID: "other"},
		{UserID: "other", AllowAnySession: true},
	}
	for _, tc := range cases {
		tc.SessionID, tc.Query = created.ID, "不应该调用模型"
		if tc.UserID == "" {
			tc.UserID = "u"
		}
		if _, err := svc.Chat(ctx, tc, nil); !errors.Is(err, session.ErrForbidden) {
			t.Fatalf("general attachment %+v err = %v", tc, err)
		}
	}
	if len(fl.requestSnapshot()) != 0 {
		t.Fatal("forbidden general request reached the model")
	}
}

func TestDiagnosticMemorySourceRejectsGeneralSession(t *testing.T) {
	ctx := context.Background()
	st := persistTestStore(t)
	if err := st.Settings().Set(ctx, &store.Settings{Group: "memory", Key: "enabled", Value: "true"}); err != nil {
		t.Fatal(err)
	}
	source := &session.Session{ID: "g-memory", UserID: "u", Mode: session.ModeGeneral}
	if err := st.Sessions().Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	turn := &session.Turn{
		ID: "t-memory", SessionID: source.ID, UserID: "u", Status: session.TurnDone,
		Input: "q", Output: "a",
	}
	if err := st.Turns().Create(ctx, turn); err != nil {
		t.Fatal(err)
	}
	dm := NewDiagnosticMemories(st, authz.New(st))
	if _, err := dm.Draft(ctx, "u", source.ID, turn.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("draft from general source = %v", err)
	}
	if dm.validSource(ctx, "u", DiagnosticMemory{SourceSessionID: source.ID, SourceTurnID: turn.ID, ClusterID: "c"}) {
		t.Fatal("general source accepted for diagnostic memory")
	}
}

func TestBranchGeneralSessionStaysGeneral(t *testing.T) {
	ctx := context.Background()
	st := persistTestStore(t)
	svc := &chatService{store: st}
	source := &session.Session{
		ID: "general-source", UserID: "u", Mode: session.ModeGeneral,
		Messages: []session.Message{{Role: "tool", Content: "must-not-copy"},
			{Role: "user", Type: "text", Content: "q"}},
	}
	if err := st.Sessions().Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"t1", "t2"} {
		if err := st.Turns().Create(ctx, &session.Turn{
			ID: id, SessionID: source.ID, UserID: "u", Status: session.TurnDone,
			Input: "Question " + id, Output: "Answer " + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.BranchSession(ctx, source, "t2", "general-child", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	child, err := st.Sessions().Get(ctx, "general-child")
	if err != nil {
		t.Fatal(err)
	}
	if child.Mode != session.ModeGeneral || child.Cluster != "" || child.Namespace != "" || len(child.Coverage) != 0 {
		t.Fatalf("general branch widened boundary: %+v", child)
	}
	if mode, err := child.PlatformMode(); err != nil || mode != session.ModeGeneral {
		t.Fatalf("branch mode = %q, %v", mode, err)
	}
	if len(child.Messages) != 4 || child.Branch == nil || child.Branch.SessionID != source.ID {
		t.Fatalf("unexpected general branch: %+v", child)
	}
	for _, message := range child.Messages {
		if strings.Contains(message.Content, "must-not-copy") {
			t.Fatalf("branch copied unrelated evidence: %+v", child.Messages)
		}
	}
}
