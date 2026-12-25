package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestReconciliationAPIReceipt(t *testing.T) {
	runReconciliationAPIReceipt(t, newTestStore(t).(*dbStore))
}
func TestReconciliationAPIReceiptMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runReconciliationAPIReceipt(t, db.(*dbStore))
}
func runReconciliationAPIReceipt(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	createV19Execution(t, db, "execution", "cluster_tool")
	first := claimV19Execution(t, db, "cluster_tool", "first")
	_, err := db.IssueExecutionPermit(ctx, first.Fence, "permit", first.SpecDigest, "")
	must(err)
	_, err = db.ConsumeExecutionPermit(ctx, first.Fence, "permit", "dispatch")
	must(err)
	must(db.StartCanonicalExecution(ctx, first.Fence, "permit", "dispatch", "", ""))
	execV19TestSQL(t, db, "UPDATE executions SET lease_until=?", executionNow().Add(-time.Second))
	recovered, err := db.ClaimExecutionRecovery(ctx, "cluster_tool", "second", time.Minute)
	must(err)
	if recovered == nil {
		t.Fatal("missing recovery")
	}
	key := ExecutionRequestKey{Principal: "second", Path: "/executions/execution/reconciliation", Key: "receipt", Fingerprint: "fixed"}
	observation := []ExecutionObservation{{ObservedAt: executionNow(), Source: "receipt1"}}
	receipt, err := db.SubmitReconciliationRequest(ctx, key, recovered.Fence, "dispatch", observation, []string{"evidence1"}, ConfirmedSuccess)
	must(err)
	replay, err := db.SubmitReconciliationRequest(ctx, key, recovered.Fence, "dispatch", observation, []string{"evidence1"}, ConfirmedSuccess)
	must(err)
	if !reflect.DeepEqual(receipt, replay) {
		t.Fatal("recovery receipt changed")
	}
	view, err := db.GetExecutionView(ctx, recovered.Fence)
	must(err)
	if view.Status != "succeeded" || view.DispatchID != "dispatch" || view.Result == nil {
		t.Fatal("recovery result not visible")
	}
	_, err = db.GetExecutionView(ctx, first.Fence)
	requireV19Error(t, err, ErrExecutionClaimConflict)
	var count int
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM platform_outbox WHERE type='execution.reconciled'").Scan(&count))
	if count != 1 {
		t.Fatal("replayed recovery duplicated notification")
	}
}
