package store

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestExecutionAPIRequests(t *testing.T) { runExecutionAPIRequests(t, newTestStore(t).(*dbStore)) }

func TestExecutionAPIRequestsMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runExecutionAPIRequests(t, s.(*dbStore))
}

func runExecutionAPIRequests(t *testing.T, db *dbStore) {
	ctx := context.Background()
	caps := []ExecutionCapability{{ToolName: "scale_deployment", ToolVersion: "1"}}
	key := func(id string) ExecutionRequestKey {
		return ExecutionRequestKey{Principal: "spiffe://test/api/tool-executor/worker", Path: "/internal/v1/executions/claims", Key: id, Fingerprint: "fingerprint"}
	}
	create := func(id string) {
		t.Helper()
		createV19Execution(t, db, id, "cluster_tool")
		execV19TestSQL(t, db, "UPDATE executions SET tool_name='scale_deployment',tool_version='1' WHERE execution_id=?", id)
	}
	claim := func(k ExecutionRequestKey, finish bool) (*ExecutionAPIReceipt, error) {
		return db.ClaimExecutionRequest(ctx, k, "cluster_tool", "worker", 30*time.Second, caps, finish)
	}
	t.Run("lost response and fingerprint conflict", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("a")
		create("b")
		first, err := claim(key("request"), true)
		if err != nil || first == nil || first.Claim == nil {
			t.Fatalf("%+v %v", first, err)
		}
		second, err := claim(key("request"), true)
		if err != nil || !reflect.DeepEqual(first, second) {
			t.Fatalf("changed receipt: %+v %+v %v", first, second, err)
		}
		changed := key("request")
		changed.Fingerprint = "changed"
		_, err = claim(changed, true)
		requireV19Error(t, err, ErrIdempotencyConflict)
		var claimed int
		if err := db.db.QueryRow("SELECT COUNT(*) FROM executions WHERE status='claimed'").Scan(&claimed); err != nil || claimed != 1 {
			t.Fatalf("claimed=%d, %v", claimed, err)
		}
	})
	t.Run("empty polls and durable 204", func(t *testing.T) {
		cleanLedgerTables(t, db)
		result, err := claim(key("empty"), false)
		if result != nil || err != nil {
			t.Fatalf("%+v %v", result, err)
		}
		_, err = db.GetIdempotent(ctx, key("empty").Principal, "POST", key("empty").Path, "empty")
		requireV19Error(t, err, ErrNotFound)
		result, err = claim(key("empty"), true)
		if err != nil || result.StatusCode != 204 {
			t.Fatalf("%+v %v", result, err)
		}
		create("later")
		result, err = claim(key("empty"), true)
		if err != nil || result.StatusCode != 204 || result.Claim != nil {
			t.Fatalf("%+v %v", result, err)
		}
		result, err = claim(key("next"), true)
		if err != nil || result.Claim == nil || result.Claim.ExecutionID != "later" {
			t.Fatalf("%+v %v", result, err)
		}
	})
	t.Run("tool version filtering", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("a")
		create("b")
		execV19TestSQL(t, db, "UPDATE executions SET tool_version='2' WHERE execution_id='a'")
		result, err := claim(key("filter"), true)
		if err != nil || result.Claim == nil || result.Claim.ExecutionID != "b" {
			t.Fatalf("%+v %v", result, err)
		}
	})
	t.Run("capability matching is case sensitive", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("wrong-case")
		execV19TestSQL(t, db, "UPDATE executions SET tool_name='Scale_Deployment' WHERE execution_id='wrong-case'")
		result, err := claim(key("case"), true)
		if err != nil || result.StatusCode != 204 {
			t.Fatalf("case-insensitive capability match: %+v %v", result, err)
		}
	})
	t.Run("concurrent same key claims once", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("a")
		create("b")
		type outcome struct {
			result *ExecutionAPIReceipt
			err    error
		}
		outcomes := make(chan outcome, 4)
		var workers sync.WaitGroup
		for range 4 {
			workers.Go(func() { result, err := claim(key("concurrent"), true); outcomes <- outcome{result, err} })
		}
		workers.Wait()
		close(outcomes)
		var first *ExecutionAPIReceipt
		for result := range outcomes {
			if errors.Is(result.err, ErrExecutionClaimConflict) {
				continue
			}
			if result.err != nil {
				t.Fatal(result.err)
			}
			if first != nil && !reflect.DeepEqual(first, result.result) {
				t.Fatal("duplicate key claimed different executions")
			}
			first = result.result
		}
		if first == nil || first.Claim == nil {
			t.Fatal("no successful claim")
		}
		result, err := claim(key("concurrent"), true)
		if err != nil || !reflect.DeepEqual(first, result) {
			t.Fatalf("%+v %v", result, err)
		}
		var count int
		if err := db.db.QueryRow("SELECT COUNT(*) FROM executions WHERE status='claimed'").Scan(&count); err != nil || count != 1 {
			t.Fatalf("count=%d %v", count, err)
		}
	})
	t.Run("receipt failure rolls back claim", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("rollback")
		trigger := "CREATE TRIGGER fail_execution_receipt BEFORE UPDATE ON api_idempotency BEGIN SELECT RAISE(ABORT, 'injected receipt failure'); END"
		if db.dialect.name() == "mysql" {
			trigger = "CREATE TRIGGER fail_execution_receipt BEFORE UPDATE ON api_idempotency FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected receipt failure'"
		}
		execV19TestSQL(t, db, trigger)
		_, err := claim(key("rollback"), true)
		if err == nil {
			t.Fatal("expected receipt write failure")
		}
		execV19TestSQL(t, db, "DROP TRIGGER fail_execution_receipt")
		state, err := db.GetExecutionStartState(ctx, "rollback")
		if err != nil || state.Status != "approved" || state.ClaimGeneration != 0 {
			t.Fatalf("claim not rolled back: %+v %v", state, err)
		}
		_, err = db.GetIdempotent(ctx, key("rollback").Principal, "POST", key("rollback").Path, "rollback")
		requireV19Error(t, err, ErrNotFound)
		result, err := claim(key("rollback"), true)
		if err != nil || result.Claim == nil {
			t.Fatalf("retry failed: %+v %v", result, err)
		}
	})
	t.Run("renewal fencing and idempotency", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("renew")
		result, err := claim(key("claim"), true)
		if err != nil {
			t.Fatal(err)
		}
		fence := result.Claim.Fence
		k := key("renew")
		k.Path = "/internal/v1/executions/renew/lease"
		first, err := db.RenewExecutionRequest(ctx, k, fence, "cluster_tool", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		second, err := db.RenewExecutionRequest(ctx, k, fence, "cluster_tool", time.Minute)
		if err != nil || !reflect.DeepEqual(first, second) {
			t.Fatalf("renewal changed: %+v %+v %v", first, second, err)
		}
		k.Key = "wrong-role"
		_, err = db.RenewExecutionRequest(ctx, k, fence, "host", time.Minute)
		requireV19Error(t, err, ErrExecutionClaimConflict)
		wrong := fence
		wrong.WorkerID = "another"
		k.Key = "wrong-worker"
		_, err = db.RenewExecutionRequest(ctx, k, wrong, "cluster_tool", time.Minute)
		requireV19Error(t, err, ErrExecutionClaimConflict)
		wrong = fence
		wrong.Generation++
		k.Key = "wrong-generation"
		_, err = db.RenewExecutionRequest(ctx, k, wrong, "cluster_tool", time.Minute)
		requireV19Error(t, err, ErrExecutionClaimConflict)
		execV19TestSQL(t, db, "UPDATE executions SET status='canceling' WHERE execution_id='renew'")
		k.Key = "cancel"
		cancel, err := db.RenewExecutionRequest(ctx, k, fence, "cluster_tool", time.Minute)
		if err != nil || !cancel.CancelRequested {
			t.Fatalf("%+v %v", cancel, err)
		}
		execV19TestSQL(t, db, "UPDATE executions SET lease_until=? WHERE execution_id='renew'", executionNow().Add(-time.Second))
		k.Key = "expired"
		_, err = db.RenewExecutionRequest(ctx, k, fence, "cluster_tool", time.Minute)
		requireV19Error(t, err, ErrExecutionClaimConflict)
	})
	t.Run("consumed permit only enters recovery", func(t *testing.T) {
		cleanLedgerTables(t, db)
		create("unknown")
		first, err := claim(key("initial"), true)
		if err != nil {
			t.Fatal(err)
		}
		fence := first.Claim.Fence
		if _, err := db.IssueExecutionPermit(ctx, fence, "permit", "digest", "lease"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ConsumeExecutionPermit(ctx, fence, "permit", "original-dispatch"); err != nil {
			t.Fatal(err)
		}
		execV19TestSQL(t, db, "UPDATE executions SET lease_until=? WHERE execution_id='unknown'", executionNow().Add(-time.Second))
		result, err := claim(key("recover"), true)
		if err != nil || result.Claim == nil || !result.Claim.Recovery || result.Claim.DispatchID != "original-dispatch" || result.Claim.Fence.Generation != 2 {
			t.Fatalf("%+v %v", result, err)
		}
		_, err = db.IssueExecutionPermit(ctx, result.Claim.Fence, "new-permit", "digest", "lease")
		requireV19Error(t, err, ErrExecutionClaimConflict)
	})
}
