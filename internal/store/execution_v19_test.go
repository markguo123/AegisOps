package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func createV19Execution(t *testing.T, db *dbStore, id, executor string) {
	t.Helper()
	spec := ExecutionSpec{ExecutionID: id, SessionID: "session", ToolCallID: id, ExecutorType: executor, SpecDigest: "digest",
		Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}
	if err := db.CreateCanonicalExecution(context.Background(), spec, "approved"); err != nil {
		t.Fatal(err)
	}
}

func claimV19Execution(t *testing.T, db *dbStore, executor, worker string) *CanonicalExecutionClaim {
	t.Helper()
	claim, err := db.ClaimCanonicalExecution(context.Background(), executor, worker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return claim
}

func execV19TestSQL(t *testing.T, db *dbStore, query string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func requireV19Error(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v; want %v", err, want)
	}
}

func TestCanonicalExecutionClaim(t *testing.T) {
	runCanonicalExecutionClaim(t, chatStoreOf(t).(*dbStore))
}

func TestCanonicalExecutionPermit(t *testing.T) {
	runCanonicalExecutionPermit(t, chatStoreOf(t).(*dbStore))
}

func TestCanonicalExecutionProgress(t *testing.T) {
	runCanonicalExecutionProgress(t, chatStoreOf(t).(*dbStore))
}

func TestMigrationV19PreservesLegacyExecutions(t *testing.T) {
	db := chatStoreOf(t).(*dbStore)
	ctx := context.Background()
	for _, table := range schemaV19 {
		execV19TestSQL(t, db, "DROP TABLE "+table.name)
	}
	execV19TestSQL(t, db, "DELETE FROM schema_migrations WHERE version IN (19,44)")
	approval := &sse.Interaction{InteractionID: "approval", TurnID: "turn", ToolCallID: "call", Kind: sse.InteractionApproval, Status: sse.InteractionApproved}
	inline, err := db.CommitChat(ctx, ChatCommit{
		SessionID: "inline", CommandID: "approve",
		Turn:         &session.Turn{ID: "turn", SessionID: "inline", Status: session.TurnRunning},
		Interactions: []*sse.Interaction{approval},
		Executions:   []*ApprovedExecution{{ID: "inline-execution", ApprovalID: "approval", ToolCallID: "call", UserID: "user", ClusterID: "cluster", ToolName: "tool", Arguments: []byte("{}"), Inline: true}},
		Events:       []sse.Event{sse.NewEvent("inline", "turn", sse.EventInteractionUpdated, sse.InteractionUpdatedData{Interaction: approval})},
	})
	if err != nil {
		t.Fatal(err)
	}
	execV19TestSQL(t, db, `INSERT INTO tool_executions(session_id,tool_call_id,execution_id,approval_id,user_id,cluster_id,tool_name,arguments,status,created_at)
 VALUES ('s','t','legacy','a','u','c','tool','{}','approved',?)`, executionNow())
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	applied, expected, err := db.MigrationStatus(ctx)
	if err != nil || applied != schemaVersion || expected != schemaVersion {
		t.Fatal(applied, expected, err)
	}
	legacy, err := db.ClaimExecution(ctx, time.Minute)
	if err != nil || legacy == nil || legacy.ExecutionID != "legacy" {
		t.Fatal(legacy, err)
	}
	if err := db.StartExecution(ctx, *legacy); err != nil {
		t.Fatal(err)
	}
	if claim, err := db.ClaimExecution(ctx, time.Minute); err != nil || claim != nil {
		t.Fatal(claim, err)
	}
	if _, err := db.CommitChat(ctx, ChatCommit{
		SessionID: "inline", CommandID: "finish", ExpectedHead: inline.Head,
		Tools: []*sse.ToolCall{{ToolCallID: "call", TurnID: "turn", Name: "tool", Status: sse.ToolSucceeded}},
	}); err != nil {
		t.Fatal(err)
	}
	var completed int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM tool_executions JOIN tool_execution_outbox USING (execution_id)
 WHERE execution_id='inline-execution' AND status='succeeded' AND delivered_at IS NOT NULL`).Scan(&completed); err != nil || completed != 1 {
		t.Fatal(completed, err)
	}
	if claim := claimV19Execution(t, db, "host", "worker"); claim != nil {
		t.Fatal(claim)
	}
}
