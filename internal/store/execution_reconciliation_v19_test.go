package store

import (
	"context"
	"testing"
	"time"
)

func TestExecutionRecovery(t *testing.T) {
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
			db := chatStoreOf(t).(*dbStore)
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
			var status, evidence string
			if err := db.db.QueryRowContext(ctx, "SELECT status,evidence_refs FROM executions").Scan(&status, &evidence); err != nil || status != scenario.expected || evidence != `["receipt:dispatch"]` {
				t.Fatalf("status=%q evidence=%q err=%v", status, evidence, err)
			}
		})
	}
}
