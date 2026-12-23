package store

import (
	"context"
	"testing"
	"time"
)

func TestTargetAccessLease(t *testing.T) { runTargetAccessLease(t, newTestStore(t).(*dbStore)) }
func TestTargetAccessLeaseMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runTargetAccessLease(t, s.(*dbStore))
}
func runTargetAccessLease(t *testing.T, db *dbStore) {
	ctx := context.Background()
	createV19Execution(t, db, "lease-execution", "cluster_tool")
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	lease := TargetAccessLease{LeaseID: "lease", ExecutionID: claim.ExecutionID, ClusterID: "cluster", Constraints: `{"readOnly":true}`, ExpiresAt: executionNow().Add(20 * time.Second)}
	wrong := claim.Fence
	wrong.Generation++
	requireV19Error(t, db.CreateTargetAccessLease(ctx, wrong, lease), ErrExecutionClaimConflict)
	if err := db.CreateTargetAccessLease(ctx, claim.Fence, lease); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetTargetAccessLease(ctx, "lease")
	if err != nil || got.Revision != 1 || got.RevokedAt.Valid {
		t.Fatalf("%+v %v", got, err)
	}
	for range 2 {
		if err := db.RevokeTargetAccessLease(ctx, "lease", "revocation"); err != nil {
			t.Fatal(err)
		}
	}
	requireV19Error(t, db.RevokeTargetAccessLease(ctx, "lease", "different"), ErrTargetLeaseConflict)
	got, err = db.GetTargetAccessLease(ctx, "lease")
	if err != nil || got.Revision != 2 || !got.RevokedAt.Valid {
		t.Fatalf("%+v %v", got, err)
	}
	var events int
	if err := db.db.QueryRow("SELECT COUNT(*) FROM platform_outbox WHERE aggregate_id='lease' AND `type`='access_lease.revoked'").Scan(&events); err != nil || events != 1 {
		t.Fatalf("revocation events=%d: %v", events, err)
	}
	lease.LeaseID = "too-long"
	lease.ExpiresAt = claim.LeaseUntil.Add(time.Second)
	requireV19Error(t, db.CreateTargetAccessLease(ctx, claim.Fence, lease), ErrTargetLeaseConflict)
}
