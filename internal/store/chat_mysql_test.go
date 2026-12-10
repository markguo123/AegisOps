package store

import (
	"context"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

// 真机门禁：平台聊天每一次 flush 都经 CommitChat 写 turns。MySQL 严格模式下，
// NOT NULL 且没有 DEFAULT 的列只要不出现在 INSERT 列表里就报 Error 1364，
// 整轮交付回滚，用户看到「输出未能可靠保存」。SQLite 不强制这条规则，
// 所以只有真机 MySQL 能拦住这类回归。
func TestCommitChatTurnInsertMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	ctx := context.Background()
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate mysql: %v", err)
	}
	sess := &session.Session{ID: "s-chatmy-" + randID(), Name: "chatmy", CreatedAt: time.Now()}
	if err := s.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	cs, ok := s.(ChatStore)
	if !ok {
		t.Fatal("store does not implement ChatStore")
	}
	snapshot := `{"approval_mode":"","context_window":128000,"disabled_tools":[],"exec_auto_approve_disabled":[],"exec_shell_enabled":false,"max_iterations":30,"max_tool_calls":40,"model":"deepseek-chat","output_tokens":64000,"require_approval":true,"result_max_bytes":32768,"secret_access":"always","timeout_seconds":600,"tool_calling":"auto","turn_max_bytes":262144}`
	turn := &session.Turn{
		ID: "t-chatmy-" + randID(), SessionID: sess.ID, Status: session.TurnDone,
		Input: "排查", Output: "结论", FinishReason: "stop", TerminalReason: "done",
		Token:          session.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CachedTokens: 6, ReasoningTokens: 2},
		ConfigSnapshot: snapshot,
		FailureCounts:  map[string]int{"SCOPE_DENIED": 1},
		Approvals:      2, ApprovalWaitMs: 4500, TruncatedTools: 1, SynonymRetries: 1,
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: sess.ID, CommandID: "cmd-" + randID(), Turn: turn,
	}); err != nil {
		t.Fatalf("CommitChat 落库失败（平台聊天会直接中断）: %v", err)
	}
	got, err := s.Turns().Get(ctx, turn.ID)
	if err != nil {
		t.Fatalf("read turn: %v", err)
	}
	if got.Output != "结论" || got.TerminalReason != "done" {
		t.Fatalf("交付事实丢失: %+v", got)
	}
	if got.ConfigSnapshot != snapshot || got.Token.CachedTokens != 6 || got.Approvals != 2 {
		t.Fatalf("观测字段未落库: snapshot=%d字符 cached=%d approvals=%d",
			len(got.ConfigSnapshot), got.Token.CachedTokens, got.Approvals)
	}
}