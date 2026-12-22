package service

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// TestEnsureChatDisplaySkipsCanonicalSessions 锁定「实时回合已写入规范事件后，
// 读会话触发的旧历史迁移不得重放 messages」：否则迁移事件会把实时回合已经
// 落库的 usage、finish_reason 覆盖成来源缺失的空值（并发首发实测缺陷）。
func TestEnsureChatDisplaySkipsCanonicalSessions(t *testing.T) {
	fl := &typedStreamLLM{rounds: []typedRound{{content: "这是实时回合的答案。"}}}
	svc := testChatServiceWithFlow(t, fl, &collector{})
	cs := svc.(*chatService)
	st := cs.store
	chatStore, ok := st.(store.ChatStore)
	if !ok {
		t.Fatal("测试事实源未实现 store.ChatStore")
	}
	const sessionID = "mig-guard"
	if _, err := svc.GetOrCreateSession(sessionID, "", "qwen-plus"); err != nil {
		t.Fatal(err)
	}
	respond := make(chan string, 1)
	events, err := svc.Chat(context.Background(), ChatRequest{SessionID: sessionID, Query: "检查集群"}, respond)
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	ctx := context.Background()
	before, err := st.Turns().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 {
		t.Fatalf("前置条件：期望 1 个实时回合，实际 %d", len(before))
	}
	turnBefore := before[0]
	if turnBefore.Token.TotalTokens == 0 {
		t.Fatalf("前置条件：实时回合应已记录 token 用量，实际 %+v", turnBefore)
	}
	headBefore, _, err := chatStore.ChatHead(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if headBefore == 0 {
		t.Fatal("前置条件：实时回合应已写入规范事件")
	}

	if err := cs.EnsureChatDisplay(ctx, sessionID); err != nil {
		t.Fatalf("EnsureChatDisplay: %v", err)
	}

	headAfter, _, err := chatStore.ChatHead(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if headAfter != headBefore {
		t.Fatalf("迁移不应追加事件：head %d → %d", headBefore, headAfter)
	}
	after, err := st.Turns().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].ID != turnBefore.ID {
		t.Fatalf("迁移不应新增回合：before=%v after=%v", turnIDs(before), turnIDs(after))
	}
	if after[0].Token != turnBefore.Token {
		t.Fatalf("迁移覆盖了实时回合 token：%+v → %+v", turnBefore.Token, after[0].Token)
	}
	if after[0].FinishReason != turnBefore.FinishReason {
		t.Fatalf("迁移覆盖了 finish_reason：%q → %q", turnBefore.FinishReason, after[0].FinishReason)
	}

	migrated, err := chatStore.LegacyMigrated(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !migrated {
		t.Fatal("跳过后仍应登记迁移标记，避免每次读会话重复检查")
	}
	if n := countLegacyNotices(t, chatStore, sessionID); n != 0 {
		t.Fatalf("实时会话不应出现历史迁移提示，实际 %d 条", n)
	}
}

// TestEnsureChatDisplayImportsLegacySessions 确认上述短路没有破坏真正的旧会话迁移：
// 只有 messages、没有规范事件的会话仍应一次性导入回合、正文与提示。
func TestEnsureChatDisplayImportsLegacySessions(t *testing.T) {
	fl := &typedStreamLLM{rounds: []typedRound{{content: "不会被调用"}}}
	svc := testChatServiceWithFlow(t, fl, &collector{})
	cs := svc.(*chatService)
	chatStore, ok := cs.store.(store.ChatStore)
	if !ok {
		t.Fatal("测试事实源未实现 store.ChatStore")
	}
	const sessionID = "mig-legacy"
	sess, err := svc.GetOrCreateSession(sessionID, "", "qwen-plus")
	if err != nil {
		t.Fatal(err)
	}
	sess.Messages = []session.Message{
		{Role: "user", Type: "text", Content: "检查集群"},
		{Role: "assistant", Type: "text", Content: "历史结论"},
	}
	if err := cs.sessions.Update(sess); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if head, _, err := chatStore.ChatHead(ctx, sessionID); err != nil || head != 0 {
		t.Fatalf("前置条件：旧会话不应有规范事件，head=%d err=%v", head, err)
	}

	if err := cs.EnsureChatDisplay(ctx, sessionID); err != nil {
		t.Fatalf("EnsureChatDisplay: %v", err)
	}
	snap, err := chatStore.ChatSnapshot(ctx, sessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Turns) != 1 {
		t.Fatalf("旧会话应导入 1 个回合，实际 %d", len(snap.Turns))
	}
	if got := snap.Turns[0].TurnID; got != "legacy-"+sessionID+"-t1" {
		t.Fatalf("旧回合应使用确定性 legacy ID，实际 %q", got)
	}
	if snap.Turns[0].Status != sse.TurnStatus(session.TurnDone) {
		t.Fatalf("旧回合状态 = %q", snap.Turns[0].Status)
	}
	if n := countLegacyNotices(t, chatStore, sessionID); n != 1 {
		t.Fatalf("旧会话应保留 1 条来源缺失提示，实际 %d", n)
	}
	migrated, err := chatStore.LegacyMigrated(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !migrated {
		t.Fatal("旧会话迁移后应登记标记")
	}
	// 幂等：再次调用不再追加事件。
	head, _, err := chatStore.ChatHead(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.EnsureChatDisplay(ctx, sessionID); err != nil {
		t.Fatalf("重复 EnsureChatDisplay: %v", err)
	}
	head2, _, err := chatStore.ChatHead(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if head2 != head {
		t.Fatalf("重复迁移不应追加事件：head %d → %d", head, head2)
	}
}

func turnIDs(turns []*session.Turn) []string {
	out := make([]string, 0, len(turns))
	for _, t := range turns {
		out = append(out, t.ID)
	}
	return out
}

func countLegacyNotices(t *testing.T, cs store.ChatStore, sessionID string) int {
	t.Helper()
	events, err := cs.ChatEventsAfter(context.Background(), sessionID, 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.EventType != sse.EventNoticeCreated {
			continue
		}
		raw, err := json.Marshal(ev.Data)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("LEGACY_HISTORY_IMPORTED")) {
			n++
		}
	}
	return n
}