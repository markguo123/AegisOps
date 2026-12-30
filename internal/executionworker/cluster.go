package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

var errUnsupportedClusterSpec = errors.New("unsupported cluster execution specification")

type clusterObjectTarget struct {
	EventQuery      model.KubernetesEventQuery `json:"-"`
	ClusterID       string                     `json:"clusterId"`
	Namespace       string                     `json:"namespace"`
	Kind            string                     `json:"kind"`
	Group           string                     `json:"group"`
	Resource        string                     `json:"resource"`
	Name            string                     `json:"name"`
	InvolvedUID     string                     `json:"involvedUid,omitempty"`
	InvolvedName    string                     `json:"involvedName,omitempty"`
	Prefix          string                     `json:"prefix,omitempty"`
	UID             string                     `json:"uid"`
	ResourceVersion string                     `json:"resourceVersion"`
}

func decodeObject(raw string, dst any) bool {
	if !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst) == nil && decoder.Decode(new(any)) == io.EOF
}

func clusterObjectSpec(spec store.ExecutionSpec) (clusterObjectTarget, *int32, error) {
	var target clusterObjectTarget
	var args struct {
		Replicas   *int32
		EventQuery *model.KubernetesEventQuery
	}
	if spec.ExecutorType != "cluster_tool" || spec.ToolVersion != "1" ||
		!decodeObject(spec.Target, &target) || !decodeObject(spec.Arguments, &args) ||
		target.ClusterID == "" || target.Namespace == "" || (target.Name == "" && spec.ToolName != "get_pods" && spec.ToolName != "get_events") {
		return target, nil, errUnsupportedClusterSpec
	}
	if spec.ToolName != "get_pods" && target.Prefix != "" {
		return target, nil, errUnsupportedClusterSpec
	}
	if spec.ToolName != "get_events" && (target.InvolvedUID != "" || target.InvolvedName != "") {
		return target, nil, errUnsupportedClusterSpec
	}
	if args.EventQuery != nil {
		if spec.ToolName != "get_events" || target.InvolvedUID != "" || target.InvolvedName != "" {
			return target, nil, errUnsupportedClusterSpec
		}
		if _, _, err := args.EventQuery.Filter(time.Time{}); err != nil || (args.EventQuery.UID != "" && !workloadidentity.Identifier(args.EventQuery.UID)) {
			return target, nil, errUnsupportedClusterSpec
		}
		target.EventQuery = *args.EventQuery
	}
	switch spec.ToolName {
	case "get_events":
		if args.Replicas == nil && target.Name == "" && target.Kind == "Event" && target.Group == "" &&
			target.Resource == "events" && (target.InvolvedUID == "") == (target.InvolvedName == "") {
			return target, nil, nil
		}
	case "get_pods":
		if args.Replicas == nil && target.Name == "" && target.Prefix != "" &&
			target.Kind == "Pod" && target.Group == "" && target.Resource == "pods" {
			return target, nil, nil
		}
	case "get_pod":
		if args.Replicas == nil && target.Kind == "Pod" && target.Group == "" && target.Resource == "pods" {
			return target, nil, nil
		}
	case "get_deployment", "scale_deployment":
		if target.Kind != "Deployment" || target.Group != "apps" || target.Resource != "deployments" {
			break
		}
		if spec.ToolName == "get_deployment" && args.Replicas == nil {
			return target, nil, nil
		}
		if spec.ToolName == "scale_deployment" && args.Replicas != nil && *args.Replicas >= 0 &&
			target.UID != "" && target.ResourceVersion != "" {
			return target, args.Replicas, nil
		}
	}
	return target, nil, errUnsupportedClusterSpec
}

type ClusterRunner interface {
	ReadNamespaceEvents(context.Context, string, model.KubernetesEventQuery) (executor.PodEventSample, error)
	ReadPodEvents(context.Context, string, string, string) (executor.PodEventSample, error)
	FindPodCandidates(context.Context, string, string) (executor.PodCandidates, error)
	GetPodStatus(context.Context, string, string) (executor.ObjectStatus, error)
	GetObjectStatus(context.Context, executor.ObjectRef) (executor.ObjectStatus, error)
	ScaleBoundDeployment(context.Context, string, string, int32, string, string) (executor.Result, error)
}

type ClusterDispatcher struct {
	// Gateway supplies a worker mTLS configuration for the Gateway origin.
	Gateway func(context.Context) (*rest.Config, error)
	Resolve func(context.Context, DispatchRequest) (ClusterRunner, error)
	// KubectlBin 是受控只读 kubectl 的二进制路径；空 = PATH 查找 kubectl。
	KubectlBin string
	// MaxBytes 是单次只读命令输出上限；0 = 执行器默认值。
	MaxBytes int
}

var _ Dispatcher = ClusterDispatcher{}
var _ ClusterRunner = (*executor.Runner)(nil)

func (dispatcher ClusterDispatcher) Dispatch(ctx context.Context, request DispatchRequest) (Outcome, error) {
	spec, permit := request.Claim.ExecutionSpec, request.Permit
	if request.Claim.Recovery || !permit.ConsumedAt.Valid || permit.DispatchID == "" || permit.TargetLeaseRef == "" || permit.ExecutionID != spec.ExecutionID || permit.SpecDigest != spec.SpecDigest || permit.ClaimGeneration != request.Claim.Fence.Generation {
		return Outcome{}, errors.New("invalid cluster dispatch authorization")
	}
	if secretread.Name(spec.ToolName) {
		return dispatcher.dispatchSecretRead(ctx, request)
	}
	if operationName(spec.ToolName, spec.ToolVersion) {
		return dispatcher.dispatchOperation(ctx, request)
	}
	if spec.ToolName == KubectlToolName {
		if spec.ToolVersion == KubectlReadVersion {
			return dispatcher.dispatchKubectlRead(ctx, request)
		}
		return dispatcher.dispatchKubectlExec(ctx, request)
	}
	if spec.ToolName == PodExecObserveTool {
		return dispatcher.dispatchPodObserve(ctx, request)
	}
	if isResourceRead(spec.ToolName) {
		return dispatcher.dispatchResourceRead(ctx, request)
	}
	if scanread.Name(spec.ToolName) {
		return dispatcher.dispatchScanRead(ctx, request)
	}
	if operationName(spec.ToolName, spec.ToolVersion) {
		return dispatcher.dispatchOperation(ctx, request)
	}
	target, replicas, err := clusterObjectSpec(spec)
	if err != nil {
		return Outcome{}, err
	}
	var runner ClusterRunner
	if dispatcher.Resolve != nil {
		runner, err = dispatcher.Resolve(ctx, request)
	} else {
		runner, err = dispatcher.resolveClusterGateway(ctx, request, target.ClusterID)
	}
	if err != nil || runner == nil {
		return Outcome{}, errors.New("cluster executor unavailable")
	}
	outcome := Outcome{Confirmed: true, Goal: NotVerified}
	if spec.ToolName == "get_events" {
		var events executor.PodEventSample
		if target.InvolvedUID == "" {
			events, err = runner.ReadNamespaceEvents(ctx, target.Namespace, target.EventQuery)
		} else {
			events, err = runner.ReadPodEvents(ctx, target.Namespace, target.InvolvedName, target.InvolvedUID)
		}
		if err != nil {
			return Outcome{}, errors.New("Pod events not confirmed")
		}
		outcome.PodEvents = &events
		outcome.Goal = GoalMet
		return outcome, nil
	}
	if spec.ToolName == "get_pods" {
		candidates, err := runner.FindPodCandidates(ctx, target.Namespace, target.Prefix)
		if err != nil {
			return Outcome{}, errors.New("Pod candidate lookup not confirmed")
		}
		outcome.PodCandidates = &candidates
		outcome.Goal = GoalMet
		return outcome, nil
	}
	if replicas == nil {
		var result executor.ObjectStatus
		if spec.ToolName == "get_pod" {
			result, err = runner.GetPodStatus(ctx, target.Namespace, target.Name)
		} else {
			result, err = runner.GetObjectStatus(ctx, executor.ObjectRef{APIVersion: "apps/v1", Kind: target.Kind, Namespace: target.Namespace, Name: target.Name})
		}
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
	podExec := claim.ExecutionSpec.ToolName == KubectlToolName && (claim.ToolVersion == "1" || claim.ToolVersion == "2")
	podRead := claim.ExecutionSpec.ToolName == KubectlToolName && claim.ExecutionSpec.ToolVersion == KubectlReadVersion
	podObserve := claim.ToolName == PodExecObserveTool
	var target clusterObjectTarget
	var replicas *int32
	var err error
	if !podExec && !podObserve && !podRead && !isResourceRead(claim.ToolName) && !scanread.Name(claim.ToolName) && !operationName(claim.ToolName, claim.ToolVersion) && !secretread.Name(claim.ToolName) {
		target, replicas, err = clusterObjectSpec(claim.ExecutionSpec)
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
	if secretread.Name(claim.ToolName) {
		target, err := DecodeSecretRead(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, err
		}
		if err := checker.Authorizer.Authorize(ctx, claim.ActorID, target.Access()); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
	}
	if operationName(claim.ToolName, claim.ToolVersion) {
		target, err := DecodeOperation(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, err
		}
		if err := authorizeOperation(ctx, checker.Authorizer, claim.ActorID, target); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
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
	if isResourceRead(claim.ToolName) {
		target, err := DecodeResourceRead(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, err
		}
		if err := authorizeResourceRead(ctx, checker.Authorizer, claim.ActorID, target); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
	}
	if scanread.Name(claim.ToolName) {
		target, err := DecodeScanRead(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, err
		}
		if err := checker.Authorizer.Authorize(ctx, claim.ActorID, target.Query.Primary(target.Tool, target.ClusterID)); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
	}
	if podRead {
		read, err := decodeKubectlRead(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, nil
		}
		if err := authorizeKubectlRead(ctx, checker.Authorizer, claim.ActorID, read); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
	}
	if podObserve {
		t, err := PodExecObserveSpec(claim.ExecutionSpec)
		if err != nil {
			return Authorization{}, err
		}
		if err := authorizePodObserve(ctx, checker.Authorizer, claim.ActorID, t); err != nil {
			return Authorization{}, err
		}
		return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
	}
	actions := []string{authz.ActionRead}
	if replicas != nil {
		actions = append(actions, authz.ActionOperate)
	}
	if err := checker.Authorizer.Authorize(ctx, claim.ActorID, authz.Target{ClusterID: target.ClusterID, Namespace: target.Namespace, Resource: target.Group + "/" + target.Resource, Name: target.Name, Actions: actions}); err != nil {
		return Authorization{}, err
	}
	return Authorization{Allowed: true, TargetLeaseRef: review.TargetLeaseRef}, nil
}
