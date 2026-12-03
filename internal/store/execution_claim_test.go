package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestExecutionClaimFencing(t *testing.T) {
	db := chatStoreOf(t).(*dbStore)
	ctx := context.Background()
	_, err := db.db.ExecContext(ctx, `INSERT INTO tool_executions
 (session_id,tool_call_id,execution_id,approval_id,user_id,cluster_id,tool_name,arguments,status,created_at)
 VALUES ('s','t','e','a','u','c','tool','{}','approved',?)`, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	claims := make(chan *ExecutionClaim, 2)
	failures := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, e := db.ClaimExecution(ctx, time.Minute)
			if e != nil {
				failures <- e
				return
			}
			if c != nil {
				claims <- c
			}
		}()
	}
	wg.Wait()
	close(claims)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	var first *ExecutionClaim
	for c := range claims {
		if first != nil {
			t.Fatal("two workers claimed one action")
		}
		first = c
	}
	if first == nil {
		t.Fatal("no worker claimed action")
	}
	_, err = db.db.ExecContext(ctx, "UPDATE tool_executions SET lease_until=?", time.Now().Add(-time.Minute).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartExecution(ctx, *first); !errors.Is(err, ErrExecutionClaimConflict) {
		t.Fatalf("expired claimant accepted: %v", err)
	}
	next, err := db.ClaimExecution(ctx, time.Minute)
	if err != nil || next == nil || next.Generation != first.Generation+1 {
		t.Fatalf("reclaim failed: %+v %v", next, err)
	}
	if err := db.StartExecution(ctx, *first); !errors.Is(err, ErrExecutionClaimConflict) {
		t.Fatalf("stale claimant accepted: %v", err)
	}
	if err := db.StartExecution(ctx, *next); err != nil {
		t.Fatal(err)
	}
	if err := db.StartExecution(ctx, *next); !errors.Is(err, ErrExecutionClaimConflict) {
		t.Fatalf("duplicate start accepted: %v", err)
	}
	_, err = db.db.ExecContext(ctx, "UPDATE tool_executions SET lease_until=?", time.Now().Add(-time.Minute).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if c, err := db.ClaimExecution(ctx, time.Minute); err != nil || c != nil {
		t.Fatalf("running action reclaimed: %+v %v", c, err)
	}
}
