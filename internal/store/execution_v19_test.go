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
	db := chatStoreOf(t).(*dbStore)
	ctx := context.Background()
	createV19Execution(t, db, "host", "host")
	if claim := claimV19Execution(t, db, "sandbox", "worker"); claim != nil {
		t.Fatal(claim)
	}
	createV19Execution(t, db, "sandbox", "sandbox")
	type outcome struct {
		claim *CanonicalExecutionClaim
		err   error
	}
	outcomes := make(chan outcome, 2)
	for _, worker := range []string{"worker-one", "worker-two"} {
		go func() {
			claim, err := db.ClaimCanonicalExecution(ctx, "sandbox", worker, time.Minute)
			outcomes <- outcome{claim, err}
		}()
	}
	var first *CanonicalExecutionClaim
	for range 2 {
		result := <-outcomes
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.claim != nil {
			if first != nil {
				t.Fatal("duplicate claim")
			}
			first = result.claim
		}
	}
	if first == nil || first.ExecutionID != "sandbox" || first.Fence.Generation != 1 {
		t.Fatal(first)
	}
	if host := claimV19Execution(t, db, "host", "worker"); host == nil || host.ExecutionID != "host" {
		t.Fatal(host)
	}
	if _, err := db.RenewCanonicalExecution(ctx, first.Fence, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	execV19TestSQL(t, db, "UPDATE executions SET lease_until=? WHERE execution_id='sandbox'", executionNow().Add(-time.Second))
	_, err := db.RenewCanonicalExecution(ctx, first.Fence, time.Minute)
	requireV19Error(t, err, ErrExecutionClaimConflict)
	next := claimV19Execution(t, db, "sandbox", "replacement")
	if next == nil || next.Fence.Generation != 2 {
		t.Fatal(next)
	}
	_, err = db.RenewCanonicalExecution(ctx, first.Fence, time.Minute)
	requireV19Error(t, err, ErrExecutionClaimConflict)
	requireV19Error(t, db.StartCanonicalExecution(ctx, first.Fence, "permit", "dispatch", "", ""), ErrExecutionClaimConflict)
	_, err = db.SubmitExecutionResult(ctx, first.Fence, ExecutionResult{ResultID: "result"})
	requireV19Error(t, err, ErrExecutionClaimConflict)
}

func TestCanonicalExecutionPermit(t *testing.T) {
	db := chatStoreOf(t).(*dbStore)
	ctx := context.Background()
	createV19Execution(t, db, "first", "host")
	fence := claimV19Execution(t, db, "host", "worker").Fence
	permit, err := db.IssueExecutionPermit(ctx, fence, "expired", "digest", "")
	if err != nil {
		t.Fatal(err)
	}
	if permit.ExpiresAt.Sub(permit.CreatedAt) != 120*time.Second {
		t.Fatal(permit)
	}
	execV19TestSQL(t, db, "UPDATE execution_permits SET expires_at=? WHERE permit_id='expired'", executionNow().Add(-time.Second))
	_, err = db.ConsumeExecutionPermit(ctx, fence, "expired", "expired-dispatch")
	requireV19Error(t, err, ErrExecutionPermitConflict)
	if _, err = db.IssueExecutionPermit(ctx, fence, "live", "digest", ""); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		permit *ExecutionPermit
		err    error
	}
	outcomes := make(chan outcome, 2)
	for _, dispatch := range []string{"dispatch-one", "dispatch-two"} {
		go func() {
			value, err := db.ConsumeExecutionPermit(ctx, fence, "live", dispatch)
			outcomes <- outcome{value, err}
		}()
	}
	var consumed *ExecutionPermit
	for range 2 {
		result := <-outcomes
		if result.err != nil {
			requireV19Error(t, result.err, ErrExecutionPermitConflict)
			continue
		}
		if consumed != nil {
			t.Fatal("two dispatches consumed one permit")
		}
		consumed = result.permit
	}
	if consumed == nil || !consumed.ConsumedAt.Valid {
		t.Fatal(consumed)
	}
	for _, ids := range [][2]string{{"live", ""}, {"", consumed.DispatchID}} {
		readback, err := db.GetExecutionPermit(ctx, ids[0], ids[1])
		if err != nil || *readback != *consumed {
			t.Fatal(readback, err)
		}
	}
	again, err := db.ConsumeExecutionPermit(ctx, fence, "live", consumed.DispatchID)
	if err != nil || *again != *consumed {
		t.Fatal(again, err)
	}
	execV19TestSQL(t, db, "UPDATE executions SET lease_until=? WHERE execution_id='first'", executionNow().Add(-time.Second))
	if claim := claimV19Execution(t, db, "host", "replacement"); claim != nil {
		t.Fatal(claim)
	}
	createV19Execution(t, db, "second", "host")
	other := claimV19Execution(t, db, "host", "worker").Fence
	if _, err = db.IssueExecutionPermit(ctx, other, "other", "digest", ""); err != nil {
		t.Fatal(err)
	}
	_, err = db.ConsumeExecutionPermit(ctx, other, "other", consumed.DispatchID)
	requireV19Error(t, err, ErrExecutionPermitConflict)
}

func TestCanonicalExecutionProgress(t *testing.T) {
	db := chatStoreOf(t).(*dbStore)
	ctx := context.Background()
	createV19Execution(t, db, "first", "cluster_tool")
	fence := claimV19Execution(t, db, "cluster_tool", "worker").Fence
	if _, err := db.IssueExecutionPermit(ctx, fence, "permit", "digest", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ConsumeExecutionPermit(ctx, fence, "permit", "dispatch"); err != nil {
		t.Fatal(err)
	}
	if err := db.StartCanonicalExecution(ctx, fence, "permit", "dispatch", "", ""); err != nil {
		t.Fatal(err)
	}
	event := ExecutionEvent{EventID: "event", Type: "progress", Data: "{}"}
	first, err := db.AppendExecutionEvent(ctx, fence, event)
	if err != nil {
		t.Fatal(err)
	}
	again, err := db.AppendExecutionEvent(ctx, fence, event)
	if err != nil || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatal(again, err)
	}
	event.Data = "[]"
	_, err = db.AppendExecutionEvent(ctx, fence, event)
	requireV19Error(t, err, ErrExecutionEventOrderConflict)
	event.EventID = "next"
	_, err = db.AppendExecutionEvent(ctx, fence, event)
	requireV19Error(t, err, ErrExecutionEventOrderConflict)
	event.Index = 2
	_, err = db.AppendExecutionEvent(ctx, fence, event)
	requireV19Error(t, err, ErrExecutionEventOrderConflict)
	event.Index = 1
	if _, err = db.AppendExecutionEvent(ctx, fence, event); err != nil {
		t.Fatal(err)
	}
	result := ExecutionResult{ResultID: "result", Status: "succeeded", Summary: "{}", EvidenceRefs: "[]"}
	saved, err := db.SubmitExecutionResult(ctx, fence, result)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := db.SubmitExecutionResult(ctx, fence, result)
	if err != nil || !retry.CreatedAt.Equal(saved.CreatedAt) {
		t.Fatal(retry, err)
	}
	result.Summary = "[]"
	_, err = db.SubmitExecutionResult(ctx, fence, result)
	requireV19Error(t, err, ErrExecutionResultConflict)
	var state string
	if err := db.db.QueryRow("SELECT status FROM executions WHERE execution_id='first'").Scan(&state); err != nil || state != "succeeded" {
		t.Fatal(state, err)
	}
}

func TestMigrationV19PreservesLegacyExecutions(t *testing.T) {
	db := chatStoreOf(t).(*dbStore)
	ctx := context.Background()
	for _, table := range schemaV19 {
		execV19TestSQL(t, db, "DROP TABLE "+table.name)
	}
	execV19TestSQL(t, db, "DELETE FROM schema_migrations WHERE version=19")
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
	if err != nil || applied != 19 || expected != 19 {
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
