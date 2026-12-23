package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayDispatchAdmission(t *testing.T) {
	runGatewayDispatchAdmission(t, newTestStore(t).(*dbStore))
}
func TestGatewayDispatchAdmissionMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runGatewayDispatchAdmission(t, s.(*dbStore))
}
func runGatewayDispatchAdmission(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	createV19Execution(t, db, "execution", "cluster_tool")
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	must(db.CreateTargetAccessLease(ctx, claim.Fence, TargetAccessLease{LeaseID: "lease", ExecutionID: claim.ExecutionID, ClusterID: "cluster", Constraints: "{}", ExpiresAt: executionNow().Add(20 * time.Second)}))
	_, err := db.IssueExecutionPermit(ctx, claim.Fence, "permit", claim.SpecDigest, "lease")
	must(err)
	admit := func(fence ExecutionFence, dispatch, gateway string) error {
		return db.AdmitGatewayDispatch(ctx, fence, "lease", "permit", dispatch, "body-digest", gateway)
	}
	if err := admit(claim.Fence, "dispatch", "gateway1"); err == nil {
		t.Fatal("unconsumed permit admitted")
	}
	_, err = db.ConsumeExecutionPermit(ctx, claim.Fence, "permit", "dispatch")
	must(err)
	wrong := claim.Fence
	wrong.Generation++
	if err := admit(wrong, "dispatch", "gateway1"); err == nil {
		t.Fatal("stale generation admitted")
	}
	if err := admit(claim.Fence, "other-dispatch", "gateway1"); err == nil {
		t.Fatal("unbound dispatch admitted")
	}
	var wg sync.WaitGroup
	var winners atomic.Int32
	for _, gateway := range []string{"gateway1", "gateway2"} {
		wg.Go(func() {
			err := admit(claim.Fence, "dispatch", gateway)
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, ErrGatewayDispatchConflict) && !errors.Is(err, ErrExecutionClaimConflict) {
				t.Errorf("unexpected admission failure: %v", err)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("admission winners=%d", winners.Load())
	}
	for _, gateway := range []string{"gateway1", "gateway2"} {
		requireV19Error(t, admit(claim.Fence, "dispatch", gateway), ErrGatewayDispatchConflict)
	}
	var digest, gateway string
	var at time.Time
	must(db.db.QueryRowContext(ctx, "SELECT forward_digest,forward_gateway,forwarded_at FROM execution_permits WHERE permit_id='permit'").Scan(&digest, &gateway, &at))
	if digest != "body-digest" || gateway == "" || at.IsZero() {
		t.Fatal("admission attribution not durable")
	}
	createV19Execution(t, db, "legacy", "cluster_tool")
	legacy := claimV19Execution(t, db, "cluster_tool", "legacy-worker")
	must(db.CreateTargetAccessLease(ctx, legacy.Fence, TargetAccessLease{LeaseID: "legacy-lease", ExecutionID: legacy.ExecutionID, ClusterID: "cluster", Constraints: "{}", ExpiresAt: executionNow().Add(20 * time.Second)}))
	_, err = db.IssueExecutionPermit(ctx, legacy.Fence, "legacy-permit", legacy.SpecDigest, "legacy-lease")
	must(err)
	_, err = db.ConsumeExecutionPermit(ctx, legacy.Fence, "legacy-permit", "legacy-dispatch")
	must(err)
	must(db.withChatTx(ctx, func(tx *sql.Tx) error { return migrateGatewayDispatch(ctx, tx, db.dialect) }))
	requireV19Error(t, db.AdmitGatewayDispatch(ctx, legacy.Fence, "legacy-lease", "legacy-permit", "legacy-dispatch", "digest", "gateway"), ErrGatewayDispatchConflict)
}
