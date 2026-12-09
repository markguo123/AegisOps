package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// openFlowMySQL 给真机用例开一个独立 schema，用完即删，避免与其它用例共用库。
func openFlowMySQL(t *testing.T) store.Store {
	t.Helper()
	dsn := os.Getenv("AEGISOPS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("AEGISOPS_TEST_MYSQL_DSN not set; skipping MySQL integration test")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse mysql dsn: %v", err)
	}
	schema := "aegisops_flow_" + strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "")
	server := *cfg
	server.DBName = ""
	admin, err := sql.Open("mysql", server.FormatDSN())
	if err != nil {
		t.Fatalf("open mysql server: %v", err)
	}
	if _, err := admin.Exec("CREATE DATABASE `" + schema + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema: %v", err)
	}
	cfg.DBName = schema
	st, err := store.OpenMySQL(cfg.FormatDSN())
	if err != nil {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + schema + "`")
		admin.Close()
		t.Fatalf("open mysql: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + schema + "`")
		_ = admin.Close()
	})
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate mysql: %v", err)
	}
	return st
}

// 真机门禁：平台聊天整轮（过程流 → flush → 终态交付 → 模型历史）必须能在 MySQL 落库。
// V19 把观测列改成 MEDIUMTEXT NOT NULL（长文本不能带 DEFAULT）后，交付 INSERT 一旦
// 省略这些列就 Error 1364，用户侧表现为「输出未能可靠保存，请重新同步」、重新同步无
// 内容、会话历史全丢。SQLite 不强制该规则，只有真机 MySQL 能拦住。
func TestChatFlowDeliversOnMySQL(t *testing.T) {
	st := openFlowMySQL(t)
	col := &collector{}
	fl := &scriptedLLM{responses: []*llm.ChatResponse{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "list_resources", Arguments: json.RawMessage(`{"kind":"Node"}`)}}},
		{Content: "集群就绪，节点数正常", Usage: llm.TokenUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}},
	}}
	svc := testChatServiceWithFlowStore(t, fl, col, st).(*chatService)
	ctx := context.Background()
	sess, err := svc.GetOrCreateSession("flow-mysql", "", "model")
	if err != nil {
		t.Fatal(err)
	}
	events, err := svc.Chat(ctx, ChatRequest{SessionID: sess.ID, Query: "检查集群"}, make(chan string, 1))
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	snap, err := svc.Snapshot(ctx, sess.ID, 30)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].Status != sse.TurnDone {
		t.Fatalf("本轮未交付终态: %+v", snap.Turns)
	}
	got, err := st.Sessions().Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("模型历史未落库: %v", err)
	}
	if len(got.Messages) != 3 {
		t.Fatalf("模型历史条数 = %d", len(got.Messages))
	}
	turns, err := st.Turns().ListBySession(ctx, sess.ID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns = %+v err=%v", turns, err)
	}
	turn := turns[0]
	if turn.Status != session.TurnDone || turn.Output != "集群就绪，节点数正常" {
		t.Fatalf("交付事实丢失: %+v", turn)
	}
	if turn.ConfigSnapshot == "" {
		t.Fatal("观测旁路写未生效：config_snapshot 为空")
	}
}