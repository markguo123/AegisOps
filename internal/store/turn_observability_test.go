package store

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

// V4 P3 D8：token 分项、失败分类、审批等待与配置快照随 Turn 落库并可回读。
func TestTurnObservabilityRoundtrip(t *testing.T) {
	st, err := OpenSQLite("file:turn-obs-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sess := &session.Session{ID: "s-obs", Name: "obs", CreatedAt: time.Now()}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	turn := &session.Turn{
		ID: "t-obs", SessionID: sess.ID, Status: session.TurnDone,
		Input: "排查", Output: "结论",
		Token:          session.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CachedTokens: 6, ReasoningTokens: 2},
		FinishReason:   "stop",
		ToolCalls:      3,
		FailureCounts:  map[string]int{"SCOPE_DENIED": 1, "TIMEOUT": 2},
		Approvals:      2,
		ApprovalWaitMs: 4500,
		ConfigSnapshot: `{"model":"m"}`,
		TruncatedTools: 1,
		SynonymRetries: 1,
		CreatedAt:      time.Now(), UpdatedAt: time.Now(),
	}
	if err := st.Turns().Create(ctx, turn); err != nil {
		t.Fatal(err)
	}
	got, err := st.Turns().Get(ctx, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token.CachedTokens != 6 || got.Token.ReasoningTokens != 2 {
		t.Fatalf("token details = %+v", got.Token)
	}
	if got.FailureCounts["SCOPE_DENIED"] != 1 || got.FailureCounts["TIMEOUT"] != 2 {
		t.Fatalf("failure counts = %+v", got.FailureCounts)
	}
	if got.Approvals != 2 || got.ApprovalWaitMs != 4500 || got.ConfigSnapshot != `{"model":"m"}` {
		t.Fatalf("approval/config = %+v", got)
	}
	if got.TruncatedTools != 1 || got.SynonymRetries != 1 {
		t.Fatalf("truncation/retry = %+v", got)
	}

	got.Approvals = 3
	got.FailureCounts["RBAC_DENIED"] = 1
	if err := st.Turns().Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	list, err := st.Turns().ListBySession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Approvals != 3 || list[0].FailureCounts["RBAC_DENIED"] != 1 {
		t.Fatalf("list after update = %+v", list)
	}
}

// 平台 Web 聊天经 CommitChat/upsertTurnTx 落库（loop 在 Flow 非 nil 时跳过
// TurnUpdated），该路径曾只写 14 列导致观测字段全 0；此处守住全字段保留。
func TestCommitChatPreservesTurnObservability(t *testing.T) {
	st, err := OpenSQLite("file:turn-commit-obs-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cs, ok := st.(ChatStore)
	if !ok {
		t.Fatal("store does not implement ChatStore")
	}
	turn := &session.Turn{
		ID: "t-commit", SessionID: "s-commit", UserID: "u1", Status: session.TurnDone,
		Input: "排查", Output: "结论",
		Token:          session.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CachedTokens: 6, ReasoningTokens: 2},
		FinishReason:   "stop",
		TerminalReason: "done",
		ToolCalls:      4,
		Budget:         session.TurnBudget{Window: 128000, OutputReserve: 64000, InputEstimate: 900, InputActual: 1200, ResultLimit: 32768},
		FailureCounts:  map[string]int{"SCOPE_DENIED": 1},
		Approvals:      2,
		ApprovalWaitMs: 4500,
		ConfigSnapshot: `{"model":"m"}`,
		TruncatedTools: 1,
		SynonymRetries: 1,
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: "s-commit", CommandID: "cmd-1", Turn: turn,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Turns().Get(ctx, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ToolCalls != 4 || got.FinishReason != "stop" || got.TerminalReason != "done" {
		t.Fatalf("terminal facts = %+v", got)
	}
	if got.Token.CachedTokens != 6 || got.Token.ReasoningTokens != 2 {
		t.Fatalf("token details = %+v", got.Token)
	}
	if got.Budget != turn.Budget {
		t.Fatalf("budget = %+v", got.Budget)
	}
	if got.FailureCounts["SCOPE_DENIED"] != 1 || got.Approvals != 2 || got.ApprovalWaitMs != 4500 {
		t.Fatalf("failure/approval = %+v", got)
	}
	if got.ConfigSnapshot != `{"model":"m"}` || got.TruncatedTools != 1 || got.SynonymRetries != 1 {
		t.Fatalf("snapshot/truncation/retry = %+v", got)
	}
}

// 观测字段只能写在终态事务之外：旁路写失败不得回滚交付（终态事实与模型历史）。
// 触发器模拟 MySQL Error 1406——凡是带非空 config_snapshot 的写入一律失败。
func TestCommitChatObservabilityFailureKeepsDelivery(t *testing.T) {
	st, err := OpenSQLite("file:turn-obs-isolation-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TRIGGER fail_turn_observability_insert BEFORE INSERT ON turns
		 WHEN NEW.config_snapshot <> ''
		 BEGIN SELECT RAISE(ABORT, 'observability write failed'); END`,
		`CREATE TRIGGER fail_turn_observability_update BEFORE UPDATE ON turns
		 WHEN NEW.config_snapshot <> ''
		 BEGIN SELECT RAISE(ABORT, 'observability write failed'); END`,
	} {
		if _, err := st.(*dbStore).db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install trigger: %v", err)
		}
	}

	sess := &session.Session{
		ID: "s-iso", Name: "iso", CreatedAt: time.Now(),
		Messages: []session.Message{{Role: "user", Type: "text", Content: "排查"}},
	}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	sess.Messages = append(sess.Messages, session.Message{Role: "assistant", Type: "text", Content: "结论"})

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cs, ok := st.(ChatStore)
	if !ok {
		t.Fatal("store does not implement ChatStore")
	}
	turn := &session.Turn{
		ID: "t-iso", SessionID: sess.ID, Status: session.TurnDone,
		Input: "排查", Output: "结论",
		FinishReason:   "stop",
		TerminalReason: "done",
		FailureCounts:  map[string]int{"TIMEOUT": 1},
		ConfigSnapshot: `{"model":"m"}`,
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: sess.ID, CommandID: "cmd-iso", Turn: turn, Session: sess,
	}); err != nil {
		t.Fatalf("观测旁路写失败不得影响交付: %v", err)
	}

	got, err := st.Turns().Get(ctx, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != session.TurnDone || got.Output != "结论" || got.FinishReason != "stop" || got.TerminalReason != "done" {
		t.Fatalf("交付事实被回滚: %+v", got)
	}
	if got.ConfigSnapshot != "" || len(got.FailureCounts) != 0 {
		t.Fatalf("观测字段应保持未写入: snapshot=%q counts=%+v", got.ConfigSnapshot, got.FailureCounts)
	}
	saved, err := st.Sessions().Get(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Messages) != 2 {
		t.Fatalf("模型历史应已保存: %+v", saved.Messages)
	}
	if !strings.Contains(logs.String(), "observability write failed") {
		t.Fatalf("真实原因必须留痕给运维: %s", logs.String())
	}
}