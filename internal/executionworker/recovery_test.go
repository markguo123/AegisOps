package executionworker

import (
	"context"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

type recoveryDispatcher struct {
	Dispatcher
	observe func(context.Context, store.CanonicalExecutionClaim) (Reconciliation, error)
}

func (dispatcher recoveryDispatcher) Observe(ctx context.Context, claim store.CanonicalExecutionClaim) (Reconciliation, error) {
	return dispatcher.observe(ctx, claim)
}

func TestWorkerObservesExistingDispatch(t *testing.T) {
	for _, observed := range []bool{true, false} {
		name := "unavailable observation"
		if observed {
			name = "confirmed observation"
		}
		t.Run(name, func(t *testing.T) {
			ledger, db := fixture(t)
			ctx := t.Context()
			first, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "first", time.Minute)
			if err != nil || first == nil {
				t.Fatalf("claim: %v %v", first, err)
			}
			if _, err := ledger.IssueExecutionPermit(ctx, first.Fence, "permit", "digest", "lease"); err != nil {
				t.Fatal(err)
			}
			if _, err := ledger.ConsumeExecutionPermit(ctx, first.Fence, "permit", "dispatch"); err != nil {
				t.Fatal(err)
			}
			if err := ledger.StartCanonicalExecution(ctx, first.Fence, "permit", "dispatch", "", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE executions SET lease_until=?", time.Now().UTC().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			recovered, err := ledger.ClaimExecutionRecovery(ctx, "cluster_tool", "second", time.Minute)
			if err != nil || recovered == nil {
				t.Fatalf("recovery: %v %v", recovered, err)
			}
			var dispatcher Dispatcher = dispatchFunc(func(context.Context, DispatchRequest) (Outcome, error) {
				t.Fatal("replayed dispatch")
				return Outcome{}, nil
			})
			expected := "needs_review"
			if observed {
				expected = "succeeded"
				dispatcher = recoveryDispatcher{Dispatcher: dispatcher, observe: func(_ context.Context, claim store.CanonicalExecutionClaim) (Reconciliation, error) {
					if claim.DispatchID != "dispatch" || claim.PreviousStatus != "running" {
						t.Fatalf("wrong recovered identity: %v", claim)
					}
					return Reconciliation{Conclusion: store.ConfirmedSuccess, Observations: []store.ExecutionObservation{{ObservedAt: time.Now().UTC(), Source: "dispatch_receipt"}}}, nil
				}}
			}
			checker := checkerFunc(func(context.Context, store.CanonicalExecutionClaim) (Authorization, error) {
				t.Fatal("recovery requested a new permit")
				return Authorization{}, nil
			})
			worker, err := New(ledger, checker, dispatcher, Config{WorkerID: "second", ExecutorType: "cluster_tool"})
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.execute(ctx, *recovered); err != nil {
				t.Fatal(err)
			}
			var status string
			if err := db.QueryRowContext(ctx, "SELECT status FROM executions WHERE execution_id='job'").Scan(&status); err != nil || status != expected {
				t.Fatalf("status: %q %v", status, err)
			}
		})
	}
}
