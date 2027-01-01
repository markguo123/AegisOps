package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func TestRuntimeChatMessageProjectionSQLite(t *testing.T) {
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	testRuntimeChatMessageProjection(t, db.(*dbStore))
}
func TestRuntimeChatMessageProjectionMySQL(t *testing.T) {
	testRuntimeChatMessageProjection(t, openMySQLIsolated(t).(*dbStore))
}

func testRuntimeChatMessageProjection(t *testing.T, db *dbStore) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Migrate(ctx))
	must(db.Sessions().Create(ctx, &session.Session{ID: "session", UserID: "owner", Mode: session.ModeGeneral}))
	must(db.Turns().Create(ctx, &session.Turn{ID: "turn", SessionID: "session", UserID: "owner", Status: session.TurnRunning}))
	must(db.CreateRun(ctx, RunSpec{RunID: "run", SessionID: "session", TurnID: "turn", Status: "pending", Input: "{}", Skills: "[]"}))
	claim, err := db.ClaimRun(ctx, "runtime", time.Minute)
	must(err)
	key := func(id string) ExecutionRequestKey {
		return ExecutionRequestKey{Principal: "runtime", Path: "/run/checkpoint", Method: "PUT", Key: id, Fingerprint: id}
	}
	var cursor int64
	write := func(id string, m RuntimeChatMessage) error {
		t.Helper()
		_, err := db.WriteRunCheckpointOptions(ctx, key(id), claim.Fence, RunCheckpointInput{ExpectedCursor: cursor, Checkpoint: "{}", ChatMessage: &m})
		if err == nil {
			cursor++
		}
		return err
	}
	m := RuntimeChatMessage{Version: 1, MessageID: "first", Purpose: sse.PurposePending, Status: sse.MessageStreaming, Parts: []sse.Part{{PartID: "text", Type: sse.PartText}}}
	must(write("shell", m))
	m.Parts = append(m.Parts, sse.Part{PartID: "reason", Type: sse.PartReasoning, Text: "分析 password=never-visible\n", LastIndex: 1})
	must(write("reason", m))
	for name, alter := range map[string]func(*RuntimeChatMessage){
		"version":         func(m *RuntimeChatMessage) { m.Version = 2 },
		"role-part":       func(m *RuntimeChatMessage) { m.Parts[0].Type = "tool" },
		"index":           func(m *RuntimeChatMessage) { m.Parts[1].LastIndex = 0 },
		"removed-part":    func(m *RuntimeChatMessage) { m.Parts = m.Parts[:1] },
		"changed-type":    func(m *RuntimeChatMessage) { m.Parts[0].Type = sse.PartReasoning },
		"duplicate-id":    func(m *RuntimeChatMessage) { m.Parts[0].PartID = "reason" },
		"final-streaming": func(m *RuntimeChatMessage) { m.Purpose = sse.PurposeFinal },
	} {
		bad := m
		bad.Parts = append([]sse.Part(nil), m.Parts...)
		alter(&bad)
		if err := write(name, bad); !errors.Is(err, ErrRunClaimConflict) {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
	m.Parts[0].Text = "准备检查。"
	m.Parts[0].LastIndex = 1
	m.Status, m.Purpose = sse.MessageCompleted, sse.PurposeCommentary
	must(write("commentary", m))
	final := RuntimeChatMessage{Version: 1, MessageID: "second", Purpose: sse.PurposeFinal, Status: sse.MessageCompleted, Parts: []sse.Part{{PartID: "answer", Type: sse.PartText, Text: "最终结论。", LastIndex: 1}}}
	input := RunCheckpointInput{ExpectedCursor: cursor, Checkpoint: "{}", ChatMessage: &final}
	first, err := db.WriteRunCheckpointOptions(ctx, key("final"), claim.Fence, input)
	must(err)
	cursor++
	replay, err := db.WriteRunCheckpointOptions(ctx, key("final"), claim.Fence, input)
	must(err)
	if first.Cursor != replay.Cursor {
		t.Fatal("replay advanced cursor")
	}
	if _, err := db.WriteRunCheckpointOptions(ctx, key("legacy-second-final"), claim.Fence, RunCheckpointInput{ExpectedCursor: cursor, Checkpoint: "{}", ChatText: &RuntimeChatText{MessageID: "legacy", PartID: "legacy-text", Text: "duplicate", Complete: true}}); !errors.Is(err, ErrRunClaimConflict) {
		t.Fatalf("legacy duplicate final accepted: %v", err)
	}
	final.MessageID = "third"
	if err := write("second-final", final); !errors.Is(err, ErrRunClaimConflict) {
		t.Fatalf("second final accepted: %v", err)
	}
	if err := write("replace-completed", m); !errors.Is(err, ErrRunClaimConflict) {
		t.Fatalf("completed message overwritten: %v", err)
	}
	snapshot, err := db.ChatSnapshot(ctx, "session", 10)
	must(err)
	if len(snapshot.Items) != 2 || snapshot.Items[0].Message.Purpose != sse.PurposeCommentary || snapshot.Items[1].Message.Purpose != sse.PurposeFinal {
		t.Fatalf("wrong history order: %+v", snapshot.Items)
	}
	raw, _ := json.Marshal(snapshot)
	if strings.Contains(string(raw), "never-visible") {
		t.Fatal("secret persisted in reasoning")
	}
	sess, err := db.Sessions().Get(ctx, "session")
	must(err)
	count := 0
	for _, msg := range sess.Messages {
		if msg.Role == "assistant" {
			count++
			if msg.Content != "最终结论。" {
				t.Fatal("process entered model history")
			}
		}
	}
	if count != 1 {
		t.Fatalf("final history entries=%d", count)
	}
	stale := claim.Fence
	stale.Generation++
	if _, err := db.WriteRunCheckpointOptions(ctx, key("stale"), stale, RunCheckpointInput{ExpectedCursor: cursor, Checkpoint: "{}", ChatMessage: &final}); !errors.Is(err, ErrRunClaimConflict) {
		t.Fatalf("stale generation accepted: %v", err)
	}
}
