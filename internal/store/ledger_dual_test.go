package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// cleanLedgerTables 清空 Schema 19/20 账本表。领取接口按 executor_type 扫全库
// (ORDER BY created_at LIMIT 1)，复用测试库时旧数据会干扰互斥断言；恢复测试还用
// 裸 SELECT ... FROM executions 要求全表仅一行。每次 runner 开头清理保证方言中立、可重复跑。
func cleanLedgerTables(t *testing.T, db *dbStore) {
	t.Helper()
	for _, table := range []string{
		"artifacts", "hosts", "script_versions", "scripts", "authz_grants",
		"platform_outbox_acks", "platform_outbox", "task_events", "api_idempotency",
		"execution_events", "execution_results", "execution_permits", "target_access_leases", "executions",
		"run_checkpoints", "task_runs", "task_targets", "task_comments", "task_reviews", "task_shares", "task_approvals", "tasks",
	} {
		execV19TestSQL(t, db, "DELETE FROM "+table)
	}
}

func runCanonicalExecutionClaim(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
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

func runCanonicalExecutionPermit(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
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

func runCanonicalExecutionProgress(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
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

func runExecutionRecovery(t *testing.T, db *dbStore) {
	t.Helper()
	for _, scenario := range []struct {
		name       string
		started    bool
		conclusion ReconciliationConclusion
		expected   string
	}{
		{"running", true, ConfirmedSuccess, "succeeded"},
		{"consumed_claim", false, CannotDetermine, "needs_review"},
		{"partial_effects", true, PartialEffects, "failed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cleanLedgerTables(t, db)
			ctx := context.Background()
			createV19Execution(t, db, "execution", "cluster_tool")
			first := claimV19Execution(t, db, "cluster_tool", "first")
			if _, err := db.IssueExecutionPermit(ctx, first.Fence, "permit", "digest", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ConsumeExecutionPermit(ctx, first.Fence, "permit", "dispatch"); err != nil {
				t.Fatal(err)
			}
			if scenario.started {
				if err := db.StartCanonicalExecution(ctx, first.Fence, "permit", "dispatch", "", ""); err != nil {
					t.Fatal(err)
				}
			}
			execV19TestSQL(t, db, "UPDATE executions SET lease_until=?", executionNow().Add(-time.Second))
			if ordinary, err := db.ClaimCanonicalExecution(ctx, "cluster_tool", "ordinary", time.Minute); ordinary != nil || err != nil {
				t.Fatalf("ordinary claim: %v %v", ordinary, err)
			}
			recovered, err := db.ClaimExecutionRecovery(ctx, "cluster_tool", "second", time.Minute)
			if err != nil || recovered == nil || !recovered.Recovery || recovered.DispatchID != "dispatch" || recovered.Fence.Generation != first.Fence.Generation+1 {
				t.Fatalf("recovery claim: %v %v", recovered, err)
			}
			observations := []ExecutionObservation{{ObservedAt: time.Now().UTC(), Source: "test_receipt"}}
			requireV19Error(t, db.SubmitExecutionReconciliation(ctx, first.Fence, "dispatch", observations, nil, scenario.conclusion), ErrExecutionClaimConflict)
			if err := db.SubmitExecutionReconciliation(ctx, recovered.Fence, "dispatch", observations, []string{"receipt:dispatch"}, scenario.conclusion); err != nil {
				t.Fatal(err)
			}
			if scenario.conclusion == CannotDetermine {
				execV19TestSQL(t, db, "UPDATE executions SET lease_until=?", executionNow().Add(-time.Second))
				next, err := db.ClaimExecutionRecovery(ctx, "cluster_tool", "third", time.Minute)
				if err != nil || next != nil {
					t.Fatalf("unresolved dispatch was automatically reclaimed: %v %v", next, err)
				}
			}

			var status, evidence string
			if err := db.db.QueryRowContext(ctx, "SELECT status,evidence_refs FROM executions").Scan(&status, &evidence); err != nil || status != scenario.expected || evidence != `["receipt:dispatch"]` {
				t.Fatalf("status=%q evidence=%q err=%v", status, evidence, err)
			}
		})
	}
}

func runV20ActiveRunCAS(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	ctx := context.Background()
	mustV20(t, db.CreateTask(ctx, taskSpecV20()))
	requireV19Error(t, db.CreateTask(ctx, taskSpecV20()), ErrExists)
	mustV20(t, db.CreateRun(ctx, runSpecV20("first")))
	mustV20(t, db.CreateRun(ctx, runSpecV20("second")))
	requireV19Error(t, db.SetActiveRun(ctx, "task", "first", 9), ErrActiveRunConflict)
	task, err := db.GetTask(ctx, "task")
	mustV20(t, err)
	if task.ActiveRunID != "" || task.Revision != 1 || len(task.Targets) != 1 || task.Targets[0] != taskSpecV20().Targets[0] {
		t.Fatal(task)
	}
	mustV20(t, db.SetActiveRun(ctx, "task", "first", 1))
	requireV19Error(t, db.SetActiveRun(ctx, "task", "second", 2), ErrActiveRunConflict)
	requireV19Error(t, db.ClearActiveRun(ctx, "task", "second"), ErrActiveRunConflict)
	mustV20(t, db.SetActiveRun(ctx, "task", "first", 2))
	task, err = db.GetTask(ctx, "task")
	mustV20(t, err)
	if task.ActiveRunID != "first" || task.Revision != 3 {
		t.Fatal(task)
	}
}

func runV20RunClaimAndFinish(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	ctx := context.Background()
	mustV20(t, db.CreateTask(ctx, taskSpecV20()))
	mustV20(t, db.CreateRun(ctx, runSpecV20("run")))
	type outcome struct {
		claim *RunClaim
		err   error
	}
	results := make(chan outcome, 2)
	for _, worker := range []string{"first", "second"} {
		go func() { claim, err := db.ClaimRun(ctx, worker, time.Minute); results <- outcome{claim, err} }()
	}
	var first *RunClaim
	for range 2 {
		result := <-results
		if result.err != nil && !errors.Is(result.err, ErrRunClaimConflict) {
			t.Fatal(result.err)
		}
		if result.claim != nil {
			if first != nil {
				t.Fatal("duplicate claim")
			}
			first = result.claim
		}
	}
	if first == nil || first.Fence.Generation != 1 || first.Revision != 2 {
		t.Fatal(first)
	}
	execV19TestSQL(t, db, "UPDATE task_runs SET lease_until=? WHERE run_id='run'", executionNow().Add(-time.Second))
	requireV19Error(t, db.StartRun(ctx, first.Fence), ErrRunClaimConflict)
	next, err := db.ClaimRun(ctx, "replacement", time.Minute)
	mustV20(t, err)
	if next == nil || next.Fence.Generation != 2 || next.Revision != 3 {
		t.Fatal(next)
	}
	_, err = db.RenewRun(ctx, first.Fence, time.Minute)
	requireV19Error(t, err, ErrRunClaimConflict)
	until, err := db.RenewRun(ctx, next.Fence, 2*time.Minute)
	mustV20(t, err)
	if !until.After(next.LeaseUntil) {
		t.Fatal(until)
	}
	mustV20(t, db.StartRun(ctx, next.Fence))
	requireV19Error(t, db.FinishRun(ctx, next.Fence, "succeeded", "done", ""), ErrActiveRunConflict)
	var status string
	mustV20(t, db.db.QueryRow("SELECT status FROM task_runs WHERE run_id='run'").Scan(&status))
	if status != "running" {
		t.Fatal(status)
	}
	mustV20(t, db.SetActiveRun(ctx, "task", "run", 1))
	mustV20(t, db.FinishRun(ctx, next.Fence, "succeeded", "done", ""))
	var active sql.NullString
	mustV20(t, db.db.QueryRow("SELECT active_run_id FROM tasks WHERE task_id='task'").Scan(&active))
	mustV20(t, db.db.QueryRow("SELECT status FROM task_runs WHERE run_id='run'").Scan(&status))
	if active.Valid || status != "succeeded" {
		t.Fatal(active, status)
	}
}

func runV20CheckpointRetention(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	ctx := context.Background()
	mustV20(t, db.CreateRun(ctx, runSpecV20("run")))
	mustV20(t, db.CreateRun(ctx, runSpecV20("other")))
	mustV20(t, db.AppendCheckpoint(ctx, "other", 1, "{}"))
	for _, cursor := range []int64{2, 3, 4, 5, 6, 1} {
		mustV20(t, db.AppendCheckpoint(ctx, "run", cursor, "{}"))
	}
	var count, minimum, maximum, latest int64
	mustV20(t, db.db.QueryRow("SELECT COUNT(*),MIN(`cursor`),MAX(`cursor`) FROM run_checkpoints WHERE run_id='run'").Scan(&count, &minimum, &maximum))
	mustV20(t, db.db.QueryRow("SELECT checkpoint_cursor FROM task_runs WHERE run_id='run'").Scan(&latest))
	if count != 5 || minimum != 2 || maximum != 6 || latest != 6 {
		t.Fatal(count, minimum, maximum, latest)
	}
	mustV20(t, db.db.QueryRow("SELECT COUNT(*) FROM run_checkpoints WHERE run_id='other'").Scan(&count))
	if count != 1 {
		t.Fatal(count)
	}
}

func runV20InvalidStatuses(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	ctx := context.Background()
	task, run := taskSpecV20(), runSpecV20("run")
	task.Status, run.Status = "invalid", "invalid"
	for _, err := range []error{db.CreateTask(ctx, task), db.CreateRun(ctx, run), db.FinishRun(ctx, RunFence{}, "running", "", "")} {
		if err == nil {
			t.Fatal("invalid status accepted")
		}
	}
}

// runLedgerSchemaCheckMySQL 在 MySQL 上确认 Schema 19/20 全部表与 v20 索引已建、迁移版本到位。
// 用 information_schema（DATABASE() 限定当前测试库），不依赖 sqlite_master。
func runLedgerSchemaCheckMySQL(t *testing.T, db *dbStore) {
	t.Helper()
	ctx := context.Background()
	tables := []string{"executions", "execution_permits", "execution_results", "execution_events", "target_access_leases"}
	for _, table := range slices.Concat(schemaV20, schemaV21, schemaV22) {
		tables = append(tables, table.name)
	}
	for _, name := range tables {
		var found int
		if err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?", name).Scan(&found); err != nil || found != 1 {
			t.Fatalf("table %s missing: %d %v", name, found, err)
		}
	}
	for _, idx := range slices.Concat(schemaV20Indexes, schemaV21Indexes, schemaV22Indexes) {
		var found int
		if err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name=?", idx.table, idx.name).Scan(&found); err != nil || found != strings.Count(idx.cols, ",")+1 {
			t.Fatalf("index %s on %s missing: %d %v", idx.name, idx.table, found, err)
		}
	}
	var version int
	if err := db.db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migration version=%d want=%d err=%v", version, schemaVersion, err)
	}
}
