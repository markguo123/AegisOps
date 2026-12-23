package executionworker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func podExecClaim() store.CanonicalExecutionClaim {
	argv := []string{"ps", "-ef"}
	target := `{"clusterId":"cluster","namespace":"prod","kind":"Pod","group":"","resource":"pods","name":"api","uid":"pod-uid","container":"app","podUid":"pod-uid","argvDigest":"` + cmdplan.ArgvDigest(argv) + `"}`
	return store.CanonicalExecutionClaim{
		ExecutionSpec: store.ExecutionSpec{ExecutionID: "execution", SessionID: "session", ApprovalID: "approval", ActorID: "actor", ExecutorType: "cluster_tool", ToolName: PodExecToolName, ToolVersion: "1", SpecDigest: "digest", CredentialVersion: "version", Arguments: `{"namespace":"prod","pod":"api","container":"app","argv":["ps","-ef"]}`, Target: target, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"},
		Fence:         store.ExecutionFence{ExecutionID: "execution", WorkerID: "worker", Generation: 2},
	}
}

type accessReviewFunc func(context.Context, store.CanonicalExecutionClaim) (StartReview, error)

func (review accessReviewFunc) ReviewStart(ctx context.Context, claim store.CanonicalExecutionClaim) (StartReview, error) {
	return review(ctx, claim)
}
func (review accessReviewFunc) ReviewAccess(ctx context.Context, claim store.CanonicalExecutionClaim) (StartReview, error) {
	return review(ctx, claim)
}

func TestPodExecLeaseResolver(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "exec-leases.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ledger, leases := db.(store.CanonicalExecutionStore), db.(store.TargetAccessLeaseStore)
	claim := podExecClaim()
	if err := ledger.CreateCanonicalExecution(ctx, claim.ExecutionSpec, "approved"); err != nil {
		t.Fatal(err)
	}
	current, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var authorized authz.Target
	resolver := ClusterLeaseResolver{Store: leases, Credentials: credentialVersionFunc(func(context.Context, string) (string, error) { return "version", nil }), Authorizer: authorizeFunc(func(_ context.Context, actor string, target authz.Target) error {
		if actor != "actor" {
			t.Fatal("wrong actor")
		}
		authorized = target
		return nil
	})}
	id, err := resolver.Resolve(ctx, *current)
	if err != nil {
		t.Fatal(err)
	}
	if authorized.Resource != "/pods" || authorized.Subresource != "exec" || authorized.Name != "api" || authorized.Namespace != "prod" || len(authorized.Actions) != 1 || authorized.Actions[0] != authz.ActionExec {
		t.Fatalf("pod exec authorized as %+v", authorized)
	}
	lease, err := leases.GetTargetAccessLease(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var constraints ClusterLeaseConstraints
	if err := json.Unmarshal([]byte(lease.Constraints), &constraints); err != nil {
		t.Fatal(err)
	}
	if constraints.Subresource != "exec" || constraints.Resource != "pods" || constraints.Group != "" || len(constraints.Verbs) != 1 || constraints.Verbs[0] != "create" || constraints.PodUID != "pod-uid" || constraints.Container != "app" || constraints.ArgvDigest != cmdplan.ArgvDigest([]string{"ps", "-ef"}) || constraints.Replicas != nil {
		t.Fatalf("unbound exec lease: %+v", constraints)
	}

	tampered := *current
	tampered.ExecutionSpec.Target = strings.Replace(tampered.ExecutionSpec.Target, constraints.ArgvDigest, cmdplan.ArgvDigest([]string{"sh", "-c", "id"}), 1)
	if id, err := resolver.Resolve(ctx, tampered); err == nil || id != "" {
		t.Fatal("argv digest mismatch issued lease")
	}
	tampered = *current
	tampered.ExecutionSpec.Target = strings.Replace(tampered.ExecutionSpec.Target, `"pod-uid"`, `"other-uid"`, 1)
	if id, err := resolver.Resolve(ctx, tampered); err == nil || id != "" {
		t.Fatal("Pod UID mismatch issued lease")
	}
	tampered = *current
	tampered.ExecutionSpec.Arguments = `{"namespace":"other","pod":"api","argv":["ps","-ef"]}`
	if id, err := resolver.Resolve(ctx, tampered); err == nil || id != "" {
		t.Fatal("argument namespace mismatch issued lease")
	}
	tampered = *current
	tampered.ExecutionSpec.ToolVersion = "2"
	if id, err := resolver.Resolve(ctx, tampered); err == nil || id != "" {
		t.Fatal("unknown tool version issued lease")
	}
}

func TestPodExecStartReview(t *testing.T) {
	claim := podExecClaim()
	checker := ClusterAuthorizationChecker{Source: accessReviewFunc(func(context.Context, store.CanonicalExecutionClaim) (StartReview, error) {
		return StartReview{ClaimCurrent: true, ActorActive: true, ApprovalValid: true, CredentialVersion: "version", SpecDigest: "digest", TargetLeaseRef: "lease"}, nil
	}), Authorizer: authorizeFunc(func(_ context.Context, actor string, target authz.Target) error {
		if actor != "actor" || target.Subresource != "exec" || target.Resource != "/pods" || target.Name != "api" || len(target.Actions) != 1 || target.Actions[0] != authz.ActionExec {
			t.Fatal("unexpected pod exec target")
		}
		return nil
	})}
	result, err := checker.CheckStart(context.Background(), claim)
	if err != nil || !result.Allowed || result.TargetLeaseRef != "lease" {
		t.Fatalf("pod exec start review: %+v %v", result, err)
	}
	if result, err := checker.CheckAccess(context.Background(), claim); err != nil || !result.Allowed {
		t.Fatalf("pod exec access review: %+v %v", result, err)
	}
}
