package executionworker

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/apimachinery/pkg/types"
)

type reviewFunc func(context.Context, store.CanonicalExecutionClaim) (StartReview, error)

func (review reviewFunc) ReviewStart(ctx context.Context, claim store.CanonicalExecutionClaim) (StartReview, error) {
	return review(ctx, claim)
}

type authorizeFunc func(context.Context, string, authz.Target) error

func (authorize authorizeFunc) Authorize(ctx context.Context, actor string, target authz.Target) error {
	return authorize(ctx, actor, target)
}

func scaleClaim() store.CanonicalExecutionClaim {
	return store.CanonicalExecutionClaim{
		ExecutionSpec: store.ExecutionSpec{ExecutionID: "execution", ApprovalID: "approval", ActorID: "actor", ExecutorType: "cluster_tool", ToolName: "scale_deployment", ToolVersion: "1", SpecDigest: "digest", CredentialVersion: "version", Arguments: `{"replicas":3}`, Target: `{"clusterId":"cluster","namespace":"prod","kind":"Deployment","group":"apps","resource":"deployments","name":"api","uid":"uid","resourceVersion":"42"}`},
		Fence:         store.ExecutionFence{ExecutionID: "execution", WorkerID: "worker", Generation: 2},
	}
}

func TestClusterAuthorizationReview(t *testing.T) {
	for _, scenario := range []struct {
		name                    string
		change                  func(*StartReview)
		authorizeErr, sourceErr error
	}{
		{name: "allowed"},
		{name: "invalid approval", change: func(review *StartReview) { review.ApprovalValid = false }},
		{name: "inactive user", change: func(review *StartReview) { review.ActorActive = false }},
		{name: "stale claim", change: func(review *StartReview) { review.ClaimCurrent = false }},
		{name: "credential mismatch", change: func(review *StartReview) { review.CredentialVersion = "rotated" }},
		{name: "digest mismatch", change: func(review *StartReview) { review.SpecDigest = "other" }},
		{name: "canceled", change: func(review *StartReview) { review.CancelRequested = true }},
		{name: "revoked", authorizeErr: errors.New("denied")},
		{name: "unavailable", sourceErr: errors.New("unavailable")},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			checker := ClusterAuthorizationChecker{Source: reviewFunc(func(context.Context, store.CanonicalExecutionClaim) (StartReview, error) {
				review := StartReview{ClaimCurrent: true, ActorActive: true, ApprovalValid: true, CredentialVersion: "version", SpecDigest: "digest", TargetLeaseRef: "lease"}
				if scenario.change != nil {
					scenario.change(&review)
				}
				return review, scenario.sourceErr
			}), Authorizer: authorizeFunc(func(_ context.Context, actor string, target authz.Target) error {
				if actor != "actor" || target.ClusterID != "cluster" || target.Namespace != "prod" || target.Name != "api" || target.Resource != "apps/deployments" || len(target.Actions) != 2 || target.Actions[1] != authz.ActionOperate {
					t.Fatalf("unexpected target: %v %v", actor, target)
				}
				return scenario.authorizeErr
			})}
			result, err := checker.CheckStart(context.Background(), scaleClaim())
			if result.Allowed != (scenario.name == "allowed") || (err != nil) != (scenario.authorizeErr != nil || scenario.sourceErr != nil) {
				t.Fatalf("review: %v %v", result, err)
			}
		})
	}
}

type scaleRunner struct {
	ClusterRunner
	scale func(context.Context, string, string, int32, string, string) (executor.Result, error)
}

func (runner scaleRunner) ScaleBoundDeployment(ctx context.Context, namespace, name string, replicas int32, uid, version string) (executor.Result, error) {
	return runner.scale(ctx, namespace, name, replicas, uid, version)
}

func TestClusterDispatchScale(t *testing.T) {
	for _, submitErr := range []error{nil, context.DeadlineExceeded} {
		request := DispatchRequest{Claim: scaleClaim(), Permit: store.ExecutionPermit{ExecutionID: "execution", DispatchID: "dispatch", SpecDigest: "digest", ClaimGeneration: 2, TargetLeaseRef: "lease", ConsumedAt: sql.NullTime{Time: time.Now(), Valid: true}}}
		dispatcher := ClusterDispatcher{Resolve: func(_ context.Context, input DispatchRequest) (ClusterRunner, error) {
			if input.Permit.TargetLeaseRef != "lease" {
				t.Fatal("wrong access lease")
			}
			return scaleRunner{scale: func(_ context.Context, namespace, name string, replicas int32, uid, version string) (executor.Result, error) {
				if namespace != "prod" || name != "api" || replicas != 3 || uid != "uid" || version != "42" {
					t.Fatal("incorrect scale mapping")
				}
				return executor.Result{SubmissionStatus: "submitted", Verification: map[string]any{"replicas": int32(3), "targetUID": types.UID("uid")}}, submitErr
			}}, nil
		}}
		outcome, err := dispatcher.Dispatch(context.Background(), request)
		if submitErr == nil && (err != nil || !outcome.Confirmed || outcome.Goal != GoalMet) {
			t.Fatalf("confirmed: %v %v", outcome, err)
		}
		if submitErr != nil && (err == nil || outcome.Confirmed) {
			t.Fatalf("unknown: %v %v", outcome, err)
		}
	}
}
