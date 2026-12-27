package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	st, _ := openFlowMySQLWithSQL(t)
	return st
}

func openFlowMySQLWithSQL(t *testing.T) (store.Store, *sql.DB) {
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
	probe, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.Close() })
	return st, probe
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

type mysqlChatRetryProbe struct {
	store.ChatStore
	sql      *sql.DB
	release  bool
	attempts []string
}

func (p *mysqlChatRetryProbe) CommitChat(ctx context.Context, c store.ChatCommit) (store.ChatCommitResult, error) {
	p.attempts = append(p.attempts, c.CommandID)
	result, err := p.ChatStore.CommitChat(ctx, c)
	if p.release && len(p.attempts) == 1 && retryableChatWrite(err) {
		if _, dropErr := p.sql.ExecContext(ctx, "DROP TRIGGER fail_chat_batch"); dropErr != nil {
			return result, dropErr
		}
	}
	return result, err
}

func TestChatMySQLRetryFaults(t *testing.T) {
	for _, release := range []bool{true, false} {
		name := "exhausted"
		if release {
			name = "recovers"
		}
		t.Run(name, func(t *testing.T) {
			st, sqlDB := openFlowMySQLWithSQL(t)
			ctx := context.Background()
			if _, err := sqlDB.Exec(`CREATE TRIGGER fail_chat_batch BEFORE INSERT ON chat_events FOR EACH ROW
				SIGNAL SQLSTATE '40001' SET MYSQL_ERRNO=1213, MESSAGE_TEXT='injected chat deadlock'`); err != nil {
				t.Fatal(err)
			}
			probe := &mysqlChatRetryProbe{ChatStore: st.(store.ChatStore), sql: sqlDB, release: release}
			var published int
			var fatal *sse.FatalData
			flow := &chatFlow{store: probe, publish: func(sse.Event) { published++ }, fatal: func(_ string, d sse.FatalData) { fatal = &d }}
			writer := &chatWriter{flow: flow, sessionID: "mysql-retry", events: []sse.Event{
				sse.NewEvent("mysql-retry", "turn", sse.EventTurnStatus, sse.TurnStatusData{TurnID: "turn"}),
			}}
			err := writer.flush()
			var mysqlErr *mysql.MySQLError
			if release {
				if err != nil || published != 1 || writer.buffered() || len(probe.attempts) != 2 {
					t.Fatalf("real MySQL retry did not deliver exactly once: %v attempts=%v published=%d", err, probe.attempts, published)
				}
			} else {
				if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1213 || len(probe.attempts) != flowMaxAttempts ||
					published != 0 || !writer.buffered() || writer.failed.Load() {
					t.Fatalf("unexpected exhausted batch: %v attempts=%v published=%d", err, probe.attempts, published)
				}
				writer.failOutput(err)
				if fatal == nil || !fatal.Retryable || !writer.failed.Load() {
					t.Fatalf("exhaustion did not emit resync event: %+v", fatal)
				}
			}
			for _, id := range probe.attempts {
				if id != probe.attempts[0] {
					t.Fatalf("commit identity changed across retries: %v", probe.attempts)
				}
			}
			events, readErr := st.(store.ChatStore).ChatEventsAfter(ctx, "mysql-retry", 0, 10)
			if readErr != nil || len(events) != published {
				t.Fatalf("replay count differs from published: %d %v", len(events), readErr)
			}
		})
	}
}

func TestChatMySQLTerminalFaultPreservesOutput(t *testing.T) {
	st, sqlDB := openFlowMySQLWithSQL(t)
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_terminal BEFORE INSERT ON turns FOR EACH ROW BEGIN
		IF NEW.status='done' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected terminal write failure'; END IF;
	END`); err != nil {
		t.Fatal(err)
	}
	svc := testChatServiceWithFlowStore(t, &scriptedLLM{responses: []*llm.ChatResponse{{Content: "保留这段正文"}}}, &collector{}, st).(*chatService)
	ctx := context.Background()
	sess, err := svc.GetOrCreateSession("mysql-terminal-fault", "", "model")
	if err != nil {
		t.Fatal(err)
	}
	events, err := svc.Chat(ctx, ChatRequest{SessionID: sess.ID, Query: "检查"}, make(chan string, 1))
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}
	snapshot, err := svc.Snapshot(ctx, sess.ID, 10)
	if err != nil || len(snapshot.Turns) != 1 || snapshot.Turns[0].Status != sse.TurnFailed {
		t.Fatalf("terminal status after fault: %+v %v", snapshot, err)
	}
	for _, item := range snapshot.Items {
		if m := item.Message; m != nil {
			for _, part := range m.Parts {
				if part.Text == "保留这段正文" {
					return
				}
			}
		}
	}
	t.Fatal("terminal failure rolled back durable output")
}
