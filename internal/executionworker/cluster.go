package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

var errUnsupportedClusterSpec = errors.New("unsupported cluster execution specification")

type deploymentTarget struct {
	ClusterID       string `json:"clusterId"`
	Namespace       string `json:"namespace"`
	Kind            string `json:"kind"`
	Group           string `json:"group"`
	Resource        string `json:"resource"`
	Name            string `json:"name"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

func decodeObject(raw string, dst any) bool {
	if !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst) == nil && decoder.Decode(new(any)) == io.EOF
}

func deploymentSpec(spec store.ExecutionSpec) (deploymentTarget, *int32, error) {
	var target deploymentTarget
	var args struct{ Replicas *int32 }
	if spec.ExecutorType == "cluster_tool" && spec.ToolVersion == "1" && decodeObject(spec.Target, &target) && decodeObject(spec.Arguments, &args) &&
		target.ClusterID != "" && target.Namespace != "" && target.Name != "" && target.Kind == "Deployment" && target.Group == "apps" && target.Resource == "deployments" {
		switch spec.ToolName {
		case "get_deployment":
			if args.Replicas == nil {
				return target, nil, nil
			}
		case "scale_deployment":
			if args.Replicas != nil && *args.Replicas >= 0 && target.UID != "" && target.ResourceVersion != "" {
				return target, args.Replicas, nil
			}
		}
	}
	return target, nil, errUnsupportedClusterSpec
}

type ClusterRunner interface {
	GetObjectStatus(context.Context, executor.ObjectRef) (executor.ObjectStatus, error)
	ScaleBoundDeployment(context.Context, string, string, int32, string, string) (executor.Result, error)
}

type ClusterDispatcher struct {
	// Gateway supplies a worker mTLS configuration for the Gateway origin.
	Gateway func(context.Context) (*rest.Config, error)
	Resolve func(context.Context, DispatchRequest) (ClusterRunner, error)
}

var _ Dispatcher = ClusterDispatcher{}
var _ ClusterRunner = (*executor.Runner)(nil)

func (dispatcher ClusterDispatcher) Dispatch(ctx context.Context, request DispatchRequest) (Outcome, error) {
	spec, permit := request.Claim.ExecutionSpec, request.Permit
	if request.Claim.Recovery || !permit.ConsumedAt.Valid || permit.DispatchID == "" || permit.TargetLeaseRef == "" || permit.ExecutionID != spec.ExecutionID || permit.SpecDigest != spec.SpecDigest || permit.ClaimGeneration != request.Claim.Fence.Generation {
		return Outcome{}, errors.New("invalid cluster dispatch authorization")
	}
	if spec.ToolName == KubectlToolName {
		return dispatcher.dispatchKubectlExec(ctx, request)
	}
	target, replicas, err := deploymentSpec(spec)
	if err != nil {
		return Outcome{}, err
	}
	var runner ClusterRunner
	if dispatcher.Resolve != nil {
		runner, err = dispatcher.Resolve(ctx, request)
	} else {
		runner, err = dispatcher.resolveDeploymentGateway(ctx, request, target.ClusterID)
	}
	if err != nil || runner == nil {
		return Outcome{}, errors.New("cluster executor unavailable")
	}
	outcome := Outcome{Confirmed: true, Goal: NotVerified}
	if replicas == nil {
		result, err := runner.GetObjectStatus(ctx, executor.ObjectRef{APIVersion: "apps/v1", Kind: target.Kind, Namespace: target.Namespace, Name: target.Name})
		if err != nil {
			return Outcome{}, errors.New("cluster read not confirmed")
		}
		outcome.ObjectStatus = &result
		outcome.Goal = GoalNotMet
		if result.Found && (target.UID == "" || result.UID == target.UID) {
			outcome.Goal = GoalMet
		}
		return outcome, nil
	}
	result, err := runner.ScaleBoundDeployment(ctx, target.Namespace, target.Name, *replicas, target.UID, target.ResourceVersion)
	if err != nil || result.SubmissionStatus != "submitted" {
		return Outcome{}, errors.New("cluster scale not confirmed")
	}
	actual, observed := result.Verification["replicas"].(int32)
	if observed && result.Verification["targetUID"] == types.UID(target.UID) {
		outcome.Goal = GoalNotMet
		if actual == *replicas {
			outcome.Goal = GoalMet
		}
	}
	return outcome, nil
}

type ClusterAuthorizer interface {
	Authorize(context.Context, string, authz.Target) error
}

type StartReview struct {
	ApprovalValid, ActorActive, ClaimCurrent, CancelRequested bool
	CredentialVersion, SpecDigest, TargetLeaseRef             string
}

type StartReviewSource interface {
	ReviewStart(context.Context, store.CanonicalExecutionClaim) (StartReview, error)
}

type ClusterAuthorizationChecker struct {
	Source     StartReviewSource
	Authorizer ClusterAuthorizer
}

var _ AuthorizationChecker = ClusterAuthorizationChecker{}
var _ ClusterAuthorizer = (*authz.Service)(nil)

func (checker ClusterAuthorizationChecker) CheckStart(ctx context.Context, claim store.CanonicalExecutionClaim) (Authorization, error) {
	return checker.check(ctx, claim, false)
}
func (checker ClusterAuthorizationChecker) CheckAccess(ctx context.Context, claim store.CanonicalExecutionClaim) (Authorization, error) {
	return checker.check(ctx, claim, true)
}
func (checker ClusterAuthorizationChecker) check(ctx context.Context, claim store.CanonicalExecutionClaim, access bool) (Authorization, error) {
	podExec := claim.ExecutionSpec.ToolName == KubectlToolName
	var target deploymentTarget
	var replicas *int32
	var err error
	if !podExec {
		target, replicas, err = deploymentSpec(claim.ExecutionSpec)
	}
	if err != nil || claim.Recovery || claim.ExecutionID == "" || claim.Fence.ExecutionID != claim.ExecutionID || claim.Fence.Generation <= 0 || claim.ActorID == "" || claim.ApprovalID == "" {
		return Authorization{}, nil
	}
	if checker.Source == nil || checker.Authorizer == nil {
		return Authorization{}, errors.New("cluster start authority unavailable")
	}
	var review StartReview
	if access {
		source, ok := checker.Source.(interface {
			ReviewAccess(context.Context, store.CanonicalExecutionClaim) (StartReview, error)
		})
		if !ok {
			return Authorization{}, errors.New("cluster access authority unavailable")
		}
		review, err = source.ReviewAccess(ctx, claim)
	} else {
		review, err = checker.Source.ReviewStart(ctx, claim)
	}
	if err != nil {
		return Authorization{}, err
	}
	if !review.ClaimCurrent || !review.ActorActive || !review.ApprovalValid || review.CancelRequested || review.SpecDigest == "" || review.SpecDigest != claim.SpecDigest || review.CredentialVersion == "" || review.CredentialVersion != claim.CredentialVersion || (!access && review.TargetLeaseRef == "") {
		return Authorization{}, nil
	}
	if podExec {
		podTarget, err := podExecSpec(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, nil
		}
		if err := checker.Authorizer.Authorize(ctx, claim.ActorID, authz.Target{ClusterID: podTarget.ClusterID, Namespace: podTarget.Namespace, Resource: "/pods", Name: podTarget.Name, Subresource: "exec", Actions: []string{authz.ActionOperate}}); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
	}
	actions := []string{authz.ActionRead}
	if replicas != nil {
		actions = append(actions, authz.ActionOperate)
	}
	if err := checker.Authorizer.Authorize(ctx, claim.ActorID, authz.Target{ClusterID: target.ClusterID, Namespace: target.Namespace, Resource: "apps/deployments", Name: target.Name, Actions: actions}); err != nil {
		return Authorization{}, err
	}
	return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
}
