package store

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"testing"
	"time"
)

func TestGatewayObservationStorage(t *testing.T) {
	runGatewayObservationStorage(t, chatStoreOf(t).(*dbStore))
}

func TestGatewayObservationStorageMySQL(t *testing.T) {
	runGatewayObservationStorage(t, openMySQLIsolated(t).(*dbStore))
}

func TestGatewayReadObservationStorage(t *testing.T) {
	runGatewayObservationStorage(t, chatStoreOf(t).(*dbStore), "resource_read_observation")
}
func TestGatewayReadObservationStorageMySQL(t *testing.T) {
	runGatewayObservationStorage(t, openMySQLIsolated(t).(*dbStore), "resource_read_observation")
}

func runGatewayObservationStorage(t *testing.T, db *dbStore, kinds ...string) {
	ctx := t.Context()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	createV19Execution(t, db, "observe", "cluster_tool")
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	until := executionNow().Add(30 * time.Second)
	if err := db.CreateTargetAccessLease(ctx, claim.Fence, TargetAccessLease{LeaseID: "lease", ExecutionID: "observe", ClusterID: "cluster", Constraints: "{}", ExpiresAt: until}); err != nil {
		t.Fatal(err)
	}
	fact := model.PodExecObservation{Kind: "pod_exec_observation", ExecutionID: "observe", Generation: claim.Fence.Generation, RequestID: "request", LeaseID: "lease", SpecDigest: "digest", CredentialVersion: "version", PodUID: "uid", Container: "app", ContainerID: "containerd://1", IsolationSnapshot: "snapshot", RBACAllowed: true, Verb: "create", ObservedAt: executionNow(), ExpiresAt: until}
	if len(kinds) > 0 {
		fact.Kind = kinds[0]
		fact.Container, fact.ContainerID, fact.IsolationSnapshot, fact.Verb = "", "", "", ""
		fact.RBACAllowed = false
		fact.ContainerNames = []string{"app"}
	}
	fact.ObservationID = GatewayObservationID(fact.ExecutionID, fact.Generation, fact.RequestID)
	if err := db.RecordGatewayObservation(ctx, claim.Fence, "gateway", fact); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordGatewayObservation(ctx, claim.Fence, "gateway", fact); err != nil {
		t.Fatal("identical receipt replay", err)
	}
	if err := db.RecordGatewayObservation(ctx, claim.Fence, "other-gateway", fact); err == nil {
		t.Fatal("accepted a conflicting receipt owner")
	}
	changed := fact
	changed.PodUID = "replaced"
	if err := db.RecordGatewayObservation(ctx, claim.Fence, "gateway", changed); err == nil {
		t.Fatal("accepted same key with different fact")
	}
	stale := claim.Fence
	stale.Generation++
	if err := db.RecordGatewayObservation(ctx, stale, "gateway", fact); err == nil {
		t.Fatal("accepted stale generation")
	}
	saved, err := db.GetGatewayObservation(ctx, fact.ObservationID)
	if err != nil || saved.PodUID != "uid" {
		t.Fatalf("saved fact: %+v %v", saved, err)
	}
	if err := db.RevokeTargetAccessLease(ctx, "lease", "revoked"); err != nil {
		t.Fatal(err)
	}
	fact.RequestID = "second"
	fact.ObservationID = GatewayObservationID(fact.ExecutionID, fact.Generation, fact.RequestID)
	if err := db.RecordGatewayObservation(ctx, claim.Fence, "gateway", fact); err == nil {
		t.Fatal("accepted a revoked observation lease")
	}
}

func TestMigration46InvalidatesOnlyUnconsumedWebExec(t *testing.T) {
	runMigration46InvalidatesOnlyUnconsumedWebExec(t, chatStoreOf(t).(*dbStore))
}
func TestMigration46InvalidatesOnlyUnconsumedWebExecMySQL(t *testing.T) {
	runMigration46InvalidatesOnlyUnconsumedWebExec(t, openMySQLIsolated(t).(*dbStore))
}
func runMigration46InvalidatesOnlyUnconsumedWebExec(t *testing.T, db *dbStore) {
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pending", "consumed", "history"} {
		createV19Execution(t, db, id, "cluster_tool")
		execV19TestSQL(t, db, `UPDATE executions SET tool_name='kubectl',tool_version='1',run_id='old-run' WHERE execution_id=?`, id)
	}
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	// Ensure the consumed fixture has a current claim without relying on order.
	if claim.ExecutionID != "consumed" {
		execV19TestSQL(t, db, `UPDATE executions SET status='approved',claimed_by=NULL,lease_until=NULL WHERE execution_id=?`, claim.ExecutionID)
		execV19TestSQL(t, db, `UPDATE executions SET created_at=? WHERE execution_id='consumed'`, executionNow().Add(-time.Hour))
		claim = claimV19Execution(t, db, "cluster_tool", "worker")
	}
	permit, err := db.IssueExecutionPermit(ctx, claim.Fence, "permit", "digest", "lease")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ConsumeExecutionPermit(ctx, claim.Fence, permit.PermitID, "dispatch"); err != nil {
		t.Fatal(err)
	}
	execV19TestSQL(t, db, `UPDATE executions SET status='succeeded' WHERE execution_id='history'`)
	execV19TestSQL(t, db, `DROP TABLE gateway_requests`)
	execV19TestSQL(t, db, `DELETE FROM schema_migrations WHERE version=46`)
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"pending": "canceled", "consumed": "claimed", "history": "succeeded"} {
		state, err := db.GetExecutionStartState(ctx, id)
		if err != nil || state.Status != want {
			t.Fatalf("%s: %+v %v", id, state, err)
		}
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal("migration replay", err)
	}
}
