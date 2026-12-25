package executionworker

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"k8s.io/client-go/rest"
	"net/http"
	"net/http/httptest"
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
	target := `{"clusterId":"cluster","namespace":"prod","kind":"Pod","group":"","resource":"pods","name":"api","uid":"pod-uid","container":"app","podUid":"pod-uid","containerId":"containerd://app","argvDigest":"` + cmdplan.ArgvDigest(argv) + `"}`
	return store.CanonicalExecutionClaim{
		ExecutionSpec: store.ExecutionSpec{ExecutionID: "execution", SessionID: "session", ApprovalID: "approval", ActorID: "actor", ExecutorType: "cluster_tool", ToolName: KubectlToolName, ToolVersion: "1", SpecDigest: "digest", CredentialVersion: "version", Arguments: `{"command":"kubectl -n prod exec api -c app -- ps -ef"}`, Target: target, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"},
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
	if authorized.Resource != "/pods" || authorized.Subresource != "exec" || authorized.Name != "api" || authorized.Namespace != "prod" || len(authorized.Actions) != 1 || authorized.Actions[0] != authz.ActionOperate {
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
	if constraints.Subresource != "exec" || constraints.Resource != "pods" || constraints.Group != "" || len(constraints.Verbs) != 2 || constraints.Verbs[0] != "create" || constraints.Verbs[1] != "get" || constraints.PodUID != "pod-uid" || constraints.Container != "app" || constraints.ArgvDigest != cmdplan.ArgvDigest([]string{"ps", "-ef"}) || constraints.Replicas != nil {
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
		if actor != "actor" || target.Subresource != "exec" || target.Resource != "/pods" || target.Name != "api" || len(target.Actions) != 1 || target.Actions[0] != authz.ActionOperate {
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

func TestKubectlDispatchUsesGatewayPermit(t *testing.T) {
	requests := make(chan *http.Request, 2)
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		http.Error(w, "test rejected upgrade", http.StatusForbidden)
	}))
	defer gateway.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
	dispatcher := ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		return &rest.Config{Host: gateway.URL, TLSClientConfig: rest.TLSClientConfig{CAData: ca}}, nil
	}}
	request := DispatchRequest{Claim: podExecClaim(), Permit: store.ExecutionPermit{
		ExecutionID: "execution", SpecDigest: "digest", ClaimGeneration: 2,
		PermitID: "permit", TargetLeaseRef: "lease", DispatchID: "dispatch",
	}}
	if _, err := dispatcher.Dispatch(context.Background(), request); err == nil || len(requests) != 0 {
		t.Fatal("dispatch without a consumed permit reached the Gateway")
	}
	request.Permit.ConsumedAt = sql.NullTime{Valid: true, Time: time.Now()}
	if outcome, err := dispatcher.Dispatch(context.Background(), request); err == nil || outcome.Confirmed {
		t.Fatalf("failed upgrade produced a confirmed result: %+v %v", outcome, err)
	}
	select {
	case got := <-requests:
		if got.Method != "POST" || got.URL.Path != "/gateway/v1/clusters/cluster/api/v1/namespaces/prod/pods/api/exec" ||
			strings.Join(got.URL.Query()["command"], " ") != "ps -ef" ||
			got.Header.Get("X-AegisOps-Permit-ID") != "permit" || got.Header.Get("X-AegisOps-Dispatch-ID") != "dispatch" {
			t.Fatalf("unexpected gateway request: %s %s", got.Method, got.URL)
		}
	default:
		t.Fatal("approved dispatch did not reach the Gateway")
	}
}

func TestKubectlDispatchOutputIsBoundedAndRedacted(t *testing.T) {
	out := execOutputBuffer{remaining: 4}
	if n, err := out.Write([]byte("abcdef")); n != 6 || err != nil || out.buffer.String() != "abcd" || !out.truncated {
		t.Fatalf("unexpected bounded write: %d %v %q", n, err, out.buffer.String())
	}
	code := 1
	result := makeResult("d", Outcome{Confirmed: true, ExitCode: &code, Stdout: "diagnostic message", Stderr: "Authorization: Bearer secret-value", OutputTruncated: true}, nil)
	if result.Status != "failed" || !strings.Contains(result.Summary, "diagnostic message") || strings.Contains(result.Summary, "secret-value") || !strings.Contains(result.Summary, "outputTruncated") {
		t.Fatalf("unexpected execution result: %+v", result)
	}
}
