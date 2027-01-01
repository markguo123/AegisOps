package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func TestRuntimeChatCheckpointMySQL(t *testing.T) {
	db := openMySQLIsolated(t).(*dbStore)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Migrate(ctx))
	must(db.Sessions().Create(ctx, &session.Session{ID: "runtime-chat", UserID: "owner"}))
	must(db.Turns().Create(ctx, &session.Turn{ID: "turn", SessionID: "runtime-chat", UserID: "owner", Status: session.TurnRunning}))
	must(db.CreateRun(ctx, RunSpec{RunID: "run", SessionID: "runtime-chat", TurnID: "turn", Status: "pending", Input: "{}", Skills: "[]"}))
	claim, err := db.ClaimRun(ctx, "runtime", time.Minute)
	must(err)
	key := func(id string) ExecutionRequestKey {
		return ExecutionRequestKey{Principal: "runtime", Path: "/run/checkpoint", Method: "PUT", Key: id, Fingerprint: id}
	}
	input := RunCheckpointInput{Checkpoint: "{}", ChatText: &RuntimeChatText{MessageID: "m", PartID: "p", LastIndex: 1, Text: "已保存"}}
	first, err := db.WriteRunCheckpointOptions(ctx, key("first"), claim.Fence, input)
	must(err)
	replay, err := db.WriteRunCheckpointOptions(ctx, key("first"), claim.Fence, input)
	must(err)
	if first.Cursor != 1 || replay.Cursor != 1 {
		t.Fatal("checkpoint replay changed cursor")
	}
	must(db.RecoverChatRuns(ctx))
	snapshot, err := db.ChatSnapshot(ctx, "runtime-chat", 10)
	must(err)
	if snapshot.Cursor != 1 || len(snapshot.Turns) != 1 || snapshot.Turns[0].Status != sse.TurnRunning ||
		len(snapshot.Items) != 1 || snapshot.Items[0].Message.Parts[0].Text != "已保存" {
		t.Fatalf("runtime snapshot lost committed text: %+v", snapshot)
	}
	input.ExpectedCursor = 1
	input.ChatText = &RuntimeChatText{MessageID: "m", PartID: "other-part", LastIndex: 2, Text: "wrong"}
	if _, err := db.WriteRunCheckpointOptions(ctx, key("invalid"), claim.Fence, input); !errors.Is(err, ErrRunClaimConflict) {
		t.Fatalf("wrong part accepted: %v", err)
	}
	input.ChatText = &RuntimeChatText{MessageID: "m", PartID: "p", LastIndex: 2, Text: "已保存并完成", Complete: true}
	next, err := db.WriteRunCheckpointOptions(ctx, key("complete"), claim.Fence, input)
	must(err)
	if next.Cursor != 2 {
		t.Fatal("invalid checkpoint consumed cursor")
	}
	events, err := db.ChatEventsAfter(ctx, "runtime-chat", 1, 2)
	must(err)
	if len(events) != 1 || events[0].EventType != sse.EventMessageCompleted {
		t.Fatalf("bad recovered events: %+v", events)
	}
	tool := &sse.ToolCall{ToolCallID: "call", Name: "get", Params: `{"password":"never-visible"}`, Status: sse.ToolRunning}
	for i, status := range []sse.ToolStatus{sse.ToolRunning, sse.ToolSucceeded} {
		tool.Status = status
		input.ExpectedCursor = int64(2 + i)
		input.ChatText = &RuntimeChatText{MessageID: "m", PartID: "p", Activity: sse.ActivityExecuting, Tool: tool}
		_, err = db.WriteRunCheckpointOptions(ctx, key(string(status)), claim.Fence, input)
		must(err)
	}
	snap, err := db.ChatSnapshot(ctx, "runtime-chat", 10)
	must(err)
	if len(snap.Items) != 2 || snap.Items[1].Tool == nil || snap.Items[1].Tool.Status != sse.ToolSucceeded || strings.Contains(snap.Items[1].Tool.Params, "never-visible") {
		t.Fatal("tool projection not safely updated")
	}
	progress, err := db.ChatEventsAfter(ctx, "runtime-chat", 2, 20)
	must(err)
	if len(progress) != 4 || progress[1].EventType != sse.EventToolUpdated || progress[3].EventType != sse.EventToolUpdated {
		t.Fatal("missing progress replay")
	}
	input.ExpectedCursor = 4
	input.ChatText = &RuntimeChatText{MessageID: "m", PartID: "p", Activity: sse.ActivityExecuting, Tool: &sse.ToolCall{ToolCallID: "unfinished", Name: "get", Status: sse.ToolRunning}}
	_, err = db.WriteRunCheckpointOptions(ctx, key("unfinished"), claim.Fence, input)
	must(err)
	_, err = db.CompleteRunRequest(ctx, key("end"), claim.Fence, 5, "succeeded", "done", nil)
	must(err)
	finished, err := db.ChatSnapshot(ctx, "runtime-chat", 10)
	must(err)
	if len(finished.Turns) != 1 || finished.Turns[0].Status != sse.TurnDone || finished.Cursor != 10 || len(finished.Items) != 3 || finished.Items[2].Tool.Status != sse.ToolUnknown {
		t.Fatalf("terminal checkpoint not published: %+v", finished)
	}
}
