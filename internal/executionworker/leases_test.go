package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"path/filepath"
	"testing"
	"time"
)

type credentialVersionFunc func(context.Context, string) (string, error)

func (f credentialVersionFunc) ExecutionVersion(ctx context.Context, id string) (string, error) {
	return f(ctx, id)
}

func TestClusterLeaseResolver(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "leases.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ledger := db.(store.CanonicalExecutionStore)
	leases := db.(store.TargetAccessLeaseStore)
	spec := scaleClaim().ExecutionSpec
	spec.SessionID = "session"
	if err := ledger.CreateCanonicalExecution(ctx, spec, "approved"); err != nil {
		t.Fatal(err)
	}
	claim, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	allowed := true
	version := "version"
	resolver := ClusterLeaseResolver{Store: leases, Credentials: credentialVersionFunc(func(context.Context, string) (string, error) { return version, nil }), Authorizer: authorizeFunc(func(_ context.Context, actor string, target authz.Target) error {
		if !allowed {
			return errors.New("revoked")
		}
		if actor != "actor" || target.Name != "api" || target.Namespace != "prod" || len(target.Actions) != 2 {
			t.Fatal("wrong authorization target")
		}
		return nil
	})}
	id, err := resolver.Resolve(ctx, *claim)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := leases.GetTargetAccessLease(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var constraints ClusterLeaseConstraints
	if err := json.Unmarshal([]byte(lease.Constraints), &constraints); err != nil {
		t.Fatal(err)
	}
	if constraints.Replicas == nil || *constraints.Replicas != 3 || constraints.UID != "uid" || constraints.ResourceVersion != "42" || constraints.SpecDigest != "digest" || lease.ExpiresAt.After(claim.LeaseUntil) {
		t.Fatalf("unbound lease: %+v", lease)
	}
	allowed = false
	if id, err := resolver.Resolve(ctx, *claim); err == nil || id != "" {
		t.Fatal("revoked authorization issued lease")
	}
	allowed = true
	version = "rotated"
	if id, err := resolver.Resolve(ctx, *claim); err == nil || id != "" {
		t.Fatal("rotated credentials issued lease")
	}
	version = "version"
	stale := *claim
	stale.Fence.Generation++
	if id, err := resolver.Resolve(ctx, stale); err == nil || id != "" {
		t.Fatal("stale holder issued lease")
	}
	recovery := *claim
	recovery.Recovery = true
	if id, err := resolver.Resolve(ctx, recovery); err == nil || id != "" {
		t.Fatal("recovery issued new lease")
	}
}

func TestNamespaceEventLeaseBindsOptionalUID(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ledger := db.(store.CanonicalExecutionStore)
	leases := db.(store.TargetAccessLeaseStore)
	spec := scaleClaim().ExecutionSpec
	spec.SessionID = "session"
	spec.ToolName = "get_events"
	spec.Target = `{"clusterId":"cluster","namespace":"prod","kind":"Event","group":"","resource":"events"}`
	spec.Arguments = `{"eventQuery":{"uid":"pod-uid","type":"Warning","limit":1}}`
	if err := ledger.CreateCanonicalExecution(ctx, spec, "approved"); err != nil {
		t.Fatal(err)
	}
	claim, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resolver := ClusterLeaseResolver{Store: leases, Credentials: credentialVersionFunc(func(context.Context, string) (string, error) {
		return "version", nil
	}), Authorizer: authorizeFunc(func(_ context.Context, _ string, target authz.Target) error {
		if target.Namespace != "prod" || target.Resource != "/events" || len(target.Actions) != 1 || target.Actions[0] != authz.ActionRead {
			t.Fatalf("unexpected authorization target: %+v", target)
		}
		return nil
	})}
	id, err := resolver.Resolve(ctx, *claim)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := leases.GetTargetAccessLease(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var constraints ClusterLeaseConstraints
	if err := json.Unmarshal([]byte(lease.Constraints), &constraints); err != nil {
		t.Fatal(err)
	}
	if constraints.InvolvedUID != "pod-uid" || len(constraints.Verbs) != 1 || constraints.Verbs[0] != "list" {
		t.Fatalf("wrong event lease: %+v", constraints)
	}
}
