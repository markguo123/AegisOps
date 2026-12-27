package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeAPIRequests(t *testing.T) { runRuntimeAPIRequests(t, newTestStore(t).(*dbStore)) }
func TestRuntimeAPIRequestsMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runRuntimeAPIRequests(t, db.(*dbStore))
}
func runRuntimeAPIRequests(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key := func(action string) ExecutionRequestKey {
		return ExecutionRequestKey{Principal: "runtime", Path: "/runs/run/" + action, Key: action, Fingerprint: action}
	}
	must(db.CreateTask(ctx, TaskSpec{TaskID: "task", OwnerID: "actor", Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(db.CreateRun(ctx, RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}))
	must(db.SetActiveRun(ctx, "task", "run", 1))
	claimed, err := db.ClaimRunRequest(ctx, key("claim"), "runtime", 30*time.Second, true, "agent.v1")
	must(err)
	fence := claimed.Run.Fence
	for i := int64(0); i < 6; i++ {
		k := key(fmt.Sprintf("checkpoint-%d", i))
		k.Method = "PUT"
		first, err := db.WriteRunCheckpointRequest(ctx, k, fence, i, `{"executionId":"already-dispatched"}`)
		must(err)
		replay, err := db.WriteRunCheckpointRequest(ctx, k, fence, i, `{"executionId":"already-dispatched"}`)
		must(err)
		if !reflect.DeepEqual(first, replay) {
			t.Fatal("checkpoint receipt changed")
		}
	}
	var count int
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM run_checkpoints WHERE run_id='run'").Scan(&count))
	if count != 5 {
		t.Fatalf("checkpoint retention=%d", count)
	}
	var writers sync.WaitGroup
	var winners atomic.Int32
	for i := 0; i < 2; i++ {
		writers.Go(func() {
			_, err := db.WriteRunCheckpointRequest(ctx, key(fmt.Sprintf("concurrent-%d", i)), fence, 6, `{"executionId":"already-dispatched"}`)
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, ErrRunClaimConflict) && !errors.Is(err, ErrExecutionClaimConflict) {
				t.Errorf("unexpected concurrent write failure: %v", err)
			}
		})
	}
	writers.Wait()
	if winners.Load() != 1 {
		t.Fatalf("checkpoint CAS winners=%d", winners.Load())
	}
	// A crashed runtime can recover its running run and the original dispatch
	// reference; the old claimant cannot write through the new generation.
	_, err = db.db.ExecContext(ctx, "UPDATE task_runs SET lease_until=? WHERE run_id='run'", executionNow().Add(-time.Second))
	must(err)
	recovered, err := db.ClaimRunRequest(ctx, key("recover"), "runtime2", 30*time.Second, true, "agent.v1")
	must(err)
	if recovered.Run == nil || recovered.Run.Fence.Generation != 2 {
		t.Fatal("running run not recoverable")
	}
	_, err = db.WriteRunCheckpointRequest(ctx, key("old"), fence, 6, "{}")
	requireV19Error(t, err, ErrRunClaimConflict)
	fence = recovered.Run.Fence
	checkpoint, err := db.ReadRunCheckpoint(ctx, fence)
	must(err)
	if checkpoint.Cursor != 7 || checkpoint.Checkpoint != `{"executionId":"already-dispatched"}` {
		t.Fatal("recovery lost dispatch reference")
	}
	first, err := db.CompleteRunRequest(ctx, key("complete"), fence, 7, "succeeded", "observed", []string{"evidence1"})
	must(err)
	replay, err := db.CompleteRunRequest(ctx, key("complete"), fence, 7, "succeeded", "observed", []string{"evidence1"})
	must(err)
	if !reflect.DeepEqual(first, replay) {
		t.Fatal("completion receipt changed")
	}
	var evidence string
	must(db.db.QueryRowContext(ctx, "SELECT evidence_refs FROM task_runs WHERE run_id='run'").Scan(&evidence))
	if evidence != `["evidence1"]` {
		t.Fatal("completion discarded evidence references")
	}
	task, err := db.GetTask(ctx, "task")
	must(err)
	if task.ActiveRunID != "" {
		t.Fatal("completed run retained active slot")
	}
}
