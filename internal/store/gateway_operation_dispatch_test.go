package store

import (
	"testing"
	"time"
)

func TestGatewayOperationRequestsAreOrderedAndSingleUse(t *testing.T) {
	db := newTestStore(t).(*dbStore)
	ctx := t.Context()
	createV19Execution(t, db, "operation", "cluster_tool")
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateTargetAccessLease(ctx, claim.Fence, TargetAccessLease{LeaseID: "lease", ExecutionID: claim.ExecutionID, ClusterID: "cluster", Constraints: "{}", ExpiresAt: executionNow().Add(20 * time.Second)}))
	_, err := db.IssueExecutionPermit(ctx, claim.Fence, "permit", claim.SpecDigest, "lease")
	must(err)
	_, err = db.ConsumeExecutionPermit(ctx, claim.Fence, "permit", "dispatch")
	must(err)
	admit := func(ordinal int) error {
		return db.AdmitGatewayOperationRequest(ctx, claim.Fence, "lease", "permit", "dispatch", ordinal, "digest", "gateway")
	}
	if err := admit(1); err == nil {
		t.Fatal("out-of-order write admitted")
	}
	must(admit(0))
	if err := admit(0); err == nil {
		t.Fatal("write replay admitted")
	}
	if err := admit(1); err == nil {
		t.Fatal("unknown previous write allowed a new write")
	}
	if err := db.CompleteGatewayOperationRequest(ctx, claim.Fence, "permit", "different-gateway", 0, "digest", true); err == nil {
		t.Fatal("foreign Gateway completed dispatch")
	}
	must(db.CompleteGatewayOperationRequest(ctx, claim.Fence, "permit", "gateway", 0, "digest", true))
	must(admit(1))
	must(db.CompleteGatewayOperationRequest(ctx, claim.Fence, "permit", "gateway", 1, "digest", false))
	if err := admit(2); err == nil {
		t.Fatal("failed previous write allowed a new write")
	}
}
