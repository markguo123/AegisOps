package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func TestChatModelHistoryProjection(t *testing.T) {
	testChatModelHistoryProjection(t, newTestStore(t).(*dbStore))
}

func TestChatModelHistoryProjectionMySQL(t *testing.T) {
	db := openMySQLIsolated(t).(*dbStore)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testChatModelHistoryProjection(t, db)
}

func testChatModelHistoryProjection(t *testing.T, db *dbStore) {
	t.Helper()
	ctx := context.Background()
	sess := &session.Session{ID: "model-history", Messages: []session.Message{
		{Role: "user", Content: "first question"},
		{Role: "assistant", Content: "private model checkpoint"},
	}}
	if err := db.Sessions().Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	legacy, err := db.Sessions().Get(ctx, sess.ID)
	if err != nil || len(legacy.Messages) != 2 {
		t.Fatalf("legacy read: %v %v", legacy, err)
	}
	commit := ChatCommit{
		CommandID: "history", SessionID: sess.ID, Session: legacy,
		Events: []sse.Event{sse.NewEvent(sess.ID, "turn", sse.EventTurnStatus, sse.TurnStatusData{TurnID: "turn"})},
	}
	result, err := db.CommitChat(ctx, commit)
	if err != nil || result.Head != 1 {
		t.Fatalf("projection commit: %+v %v", result, err)
	}
	var payload []byte
	if err := db.db.QueryRowContext(ctx, "SELECT data FROM sessions WHERE id = ?", sess.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var index session.Session
	if err := json.Unmarshal(payload, &index); err != nil || len(index.Messages) != 0 || index.MessageCount != 2 {
		t.Fatalf("metadata contains history or lost its count: %+v %v", index, err)
	}
	events, err := db.ChatEventsAfter(ctx, sess.ID, 0, 10)
	if err != nil || len(events) != 1 || events[0].EventType != sse.EventTurnStatus {
		t.Fatalf("public replay exposed or lost events: %+v %v", events, err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE chat_events SET created_at = ? WHERE session_id = ?", "2000-01-01 00:00:00", sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CommitChat(ctx, ChatCommit{CommandID: "prune", SessionID: sess.ID, ExpectedHead: result.Head}); err != nil {
		t.Fatal(err)
	}
	projected, err := db.Sessions().Get(ctx, sess.ID)
	if err != nil || len(projected.Messages) != 2 || projected.Messages[1].Content != sess.Messages[1].Content {
		t.Fatalf("model checkpoint lost after replay retention: %+v %v", projected, err)
	}
	projected.ClearMessages()
	if err := db.Sessions().Update(ctx, projected); err != nil {
		t.Fatal(err)
	}
	cleared, err := db.Sessions().Get(ctx, sess.ID)
	if err != nil || len(cleared.Messages) != 0 {
		t.Fatalf("clear restored an obsolete checkpoint: %+v %v", cleared, err)
	}
}
