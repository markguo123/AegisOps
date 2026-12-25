package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestV20ApprovalLifecycle(t *testing.T) {
	runV20ApprovalLifecycle(t, chatStoreOf(t).(*dbStore))
}

func runV20ApprovalLifecycle(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	ctx := context.Background()
	mustV20(t, db.CreateTask(ctx, taskSpecV20()))

	newApproval := func(t *testing.T, id string, ids ...string) ApprovalSpec {
		t.Helper()
		mustV20(t, db.CreateRun(ctx, runSpecV20(id)))
		return ApprovalSpec{
			ApprovalID: id, TaskID: "task", OriginType: "task", RunID: id, Proposer: "runtime",
			ActorID: "owner", SpecDigest: "digest", ExecutionIDs: ids,
		}
	}
	createExecution := func(t *testing.T, spec ApprovalSpec, id, status string) {
		t.Helper()
		mustV20(t, db.CreateCanonicalExecution(ctx, ExecutionSpec{
			ExecutionID: id, TaskID: spec.TaskID, RunID: spec.RunID, ApprovalID: spec.ApprovalID,
			ActorID: spec.ActorID, ExecutorType: "sandbox", ToolName: "test", ToolVersion: "1",
			Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
			SpecDigest: spec.SpecDigest,
		}, status))
	}
	assertApproval := func(t *testing.T, id, status string, revision int64) *TaskApproval {
		t.Helper()
		approval, err := db.GetApproval(ctx, id)
		mustV20(t, err)
		if approval.Status != status || approval.Revision != revision {
			t.Fatalf("approval %s: got %s/%d, want %s/%d", id, approval.Status, approval.Revision, status, revision)
		}
		return approval
	}
	assertExecution := func(t *testing.T, id, status string, revision int64) {
		t.Helper()
		var gotStatus string
		var gotRevision int64
		mustV20(t, db.db.QueryRow("SELECT status,revision FROM executions WHERE execution_id=?", id).Scan(&gotStatus, &gotRevision))
		if gotStatus != status || gotRevision != revision {
			t.Fatalf("execution %s: got %s/%d, want %s/%d", id, gotStatus, gotRevision, status, revision)
		}
	}

	t.Run("create and approve", func(t *testing.T) {
		spec := newApproval(t, "approve", "approve-z", "approve-a")
		for _, id := range spec.ExecutionIDs {
			createExecution(t, spec, id, "pending_approval")
		}
		mustV20(t, db.CreateApproval(ctx, spec))
		spec.Checks = "[]"
		approval := assertApproval(t, spec.ApprovalID, "pending", 1)
		if !reflect.DeepEqual(approval.ApprovalSpec, spec) || approval.DecidedAt.Valid || approval.DecidedBy != "" ||
			approval.ExpiresAt.Sub(approval.CreatedAt) != 24*time.Hour || !approval.UpdatedAt.Equal(approval.CreatedAt) {
			t.Fatalf("unexpected stored approval: %+v", approval)
		}
		requireV19Error(t, db.CreateApproval(ctx, spec), ErrExists)
		requireV19Error(t, db.DecideApproval(ctx, spec.ApprovalID, 2, "approve", "owner"), ErrApprovalConflict)
		assertApproval(t, spec.ApprovalID, "pending", 1)
		for _, id := range spec.ExecutionIDs {
			assertExecution(t, id, "pending_approval", 1)
		}

		mustV20(t, db.DecideApproval(ctx, spec.ApprovalID, 1, "approve", "owner"))
		approval = assertApproval(t, spec.ApprovalID, "approved", 2)
		if approval.DecidedBy != "owner" || !approval.DecidedAt.Valid || !approval.DecidedAt.Time.Equal(approval.UpdatedAt) {
			t.Fatalf("unexpected decision metadata: %+v", approval)
		}
		for _, id := range spec.ExecutionIDs {
			assertExecution(t, id, "approved", 2)
		}

		events, err := db.ListTaskEvents(ctx, spec.TaskID, 0, 10)
		mustV20(t, err)
		wantPayloads := []string{
			`{"approvalId":"approve","revision":1,"status":"pending"}`,
			`{"approvalId":"approve","revision":2,"status":"approved"}`,
			`{"executionId":"approve-z","revision":2,"status":"approved"}`,
			`{"executionId":"approve-a","revision":2,"status":"approved"}`,
		}
		if len(events) != len(wantPayloads) {
			t.Fatalf("unexpected approval events: %+v", events)
		}
		for i, event := range events {
			outbox, err := db.GetOutboxEvent(ctx, event.EventID)
			mustV20(t, err)
			aggregateType, aggregateID, revision := "approval", spec.ApprovalID, int64(2)
			switch i {
			case 0:
				revision = 1
			case 2, 3:
				aggregateType, aggregateID = "execution", spec.ExecutionIDs[i-2]
			}
			if event.Type != aggregateType+".updated" || event.Payload != wantPayloads[i] ||
				outbox.Type != event.Type || outbox.Payload != event.Payload || outbox.AggregateType != aggregateType ||
				outbox.AggregateID != aggregateID || outbox.Revision != revision {
				t.Fatalf("unexpected event/outbox: %+v %+v", event, outbox)
			}
		}
		requireV19Error(t, db.CreateApproval(ctx, spec), ErrExists)
		requireV19Error(t, db.DecideApproval(ctx, spec.ApprovalID, 2, "reject", "owner"), ErrApprovalConflict)
	})

	t.Run("reject", func(t *testing.T) {
		spec := newApproval(t, "reject", "reject-exec")
		createExecution(t, spec, "reject-exec", "pending_approval")
		mustV20(t, db.CreateApproval(ctx, spec))
		mustV20(t, db.DecideApproval(ctx, spec.ApprovalID, 1, "reject", "owner"))
		assertApproval(t, spec.ApprovalID, "rejected", 2)
		assertExecution(t, "reject-exec", "rejected", 2)
	})

	t.Run("replace or roll back invalid proposal", func(t *testing.T) {
		old := newApproval(t, "old", "old-exec")
		createExecution(t, old, "old-exec", "pending_approval")
		mustV20(t, db.CreateApproval(ctx, old))

		next := old
		next.ApprovalID = "new"
		next.SpecDigest = "changed"
		next.RiskSummary = "changed arguments"
		next.Checks = "[{}]"
		createExecution(t, next, "already-approved", "approved")
		for _, id := range []string{"old-exec", "already-approved", "missing"} {
			next.ExecutionIDs = []string{id}
			requireV19Error(t, db.CreateApproval(ctx, next), ErrApprovalConflict)
			_, err := db.GetApproval(ctx, next.ApprovalID)
			requireV19Error(t, err, ErrNotFound)
			assertApproval(t, old.ApprovalID, "pending", 1)
		}

		next.ExecutionIDs = []string{"new-exec"}
		createExecution(t, next, "new-exec", "pending_approval")
		events, outbox := v21Counts(t, db)
		mustV20(t, db.CreateApproval(ctx, next))
		assertV21Counts(t, db, events+2, outbox+2)
		assertApproval(t, old.ApprovalID, "superseded", 2)
		approval := assertApproval(t, next.ApprovalID, "pending", 1)
		if !reflect.DeepEqual(approval.ApprovalSpec, next) {
			t.Fatalf("unexpected replacement: %+v", approval)
		}
		requireV19Error(t, db.DecideApproval(ctx, old.ApprovalID, 2, "approve", "owner"), ErrApprovalConflict)
		assertExecution(t, "old-exec", "pending_approval", 1)
	})

	t.Run("approve rolls back all writes", func(t *testing.T) {
		spec := newApproval(t, "rollback", "rollback-first", "rollback-second")
		for _, id := range spec.ExecutionIDs {
			createExecution(t, spec, id, "pending_approval")
		}
		mustV20(t, db.CreateApproval(ctx, spec))
		events, outbox := v21Counts(t, db)
		execV19TestSQL(t, db, "UPDATE executions SET status='claimed',revision=revision+1 WHERE execution_id=?", "rollback-second")
		requireV19Error(t, db.DecideApproval(ctx, spec.ApprovalID, 1, "approve", "owner"), ErrApprovalConflict)
		approval := assertApproval(t, spec.ApprovalID, "pending", 1)
		if approval.DecidedAt.Valid || approval.DecidedBy != "" || !approval.UpdatedAt.Equal(approval.CreatedAt) {
			t.Fatalf("decision metadata survived rollback: %+v", approval)
		}
		assertV21Counts(t, db, events, outbox)
		assertExecution(t, "rollback-first", "pending_approval", 1)
		assertExecution(t, "rollback-second", "claimed", 2)
	})

	t.Run("expire", func(t *testing.T) {
		spec := newApproval(t, "expire", "expire-pending", "expire-advanced")
		for _, id := range spec.ExecutionIDs {
			createExecution(t, spec, id, "pending_approval")
		}
		mustV20(t, db.CreateApproval(ctx, spec))
		requireV19Error(t, db.ExpireApproval(ctx, spec.ApprovalID), ErrApprovalConflict)
		assertApproval(t, spec.ApprovalID, "pending", 1)
		assertExecution(t, "expire-pending", "pending_approval", 1)
		execV19TestSQL(t, db, "UPDATE executions SET status='approved',revision=revision+1 WHERE execution_id=?", "expire-advanced")
		execV19TestSQL(t, db, "UPDATE task_approvals SET expires_at=? WHERE approval_id=?", executionNow().Add(-time.Hour), spec.ApprovalID)

		events, outbox := v21Counts(t, db)
		mustV20(t, db.ExpireApproval(ctx, spec.ApprovalID))
		assertV21Counts(t, db, events+2, outbox+2)
		assertApproval(t, spec.ApprovalID, "expired", 2)
		assertExecution(t, "expire-pending", "expired", 2)
		assertExecution(t, "expire-advanced", "approved", 2)
		requireV19Error(t, db.ExpireApproval(ctx, spec.ApprovalID), ErrApprovalConflict)
	})

	t.Run("concurrent decision CAS", func(t *testing.T) {
		spec := newApproval(t, "concurrent", "concurrent-exec")
		createExecution(t, spec, "concurrent-exec", "pending_approval")
		mustV20(t, db.CreateApproval(ctx, spec))
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, actor := range []string{"owner-a", "owner-b"} {
			go func() {
				<-start
				results <- db.DecideApproval(ctx, spec.ApprovalID, 1, "approve", actor)
			}()
		}
		close(start)
		first, second := <-results, <-results
		if second == nil {
			first, second = second, first
		}
		mustV20(t, first)
		requireV19Error(t, second, ErrApprovalConflict)
		assertApproval(t, spec.ApprovalID, "approved", 2)
		assertExecution(t, "concurrent-exec", "approved", 2)
	})
}
