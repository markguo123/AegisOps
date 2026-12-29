package executioncontrol

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// TargetRequest contains request facts, never caller-selected authorization.
// For pods/exec the caller also supplies the live Pod UID, resolved container,
// its current container instance and the argv digest it is about to send.
type TargetRequest struct {
	ExecutionID string `json:"executionId"`
	Generation  int64  `json:"claimGeneration"`
	SpecDigest  string `json:"specDigest"`
	ClusterID   string `json:"clusterId"`
	Group       string `json:"group"`
	Resource    string `json:"resource"`
	Subresource string `json:"subresource,omitempty"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	Verb        string `json:"verb"`
	InvolvedUID string `json:"involvedUid,omitempty"`
	PodUID      string `json:"podUid,omitempty"`
	Container   string `json:"container,omitempty"`
	ContainerID string `json:"containerId,omitempty"`
	ArgvDigest  string `json:"argvDigest,omitempty"`
}

type TargetDecision struct {
	LeaseID     string                                  `json:"leaseId"`
	ExpiresAt   time.Time                               `json:"expiresAt"`
	Constraints executionworker.ClusterLeaseConstraints `json:"constraints"`
}

type DispatchAdmission struct {
	TargetRequest
	PermitID   string `json:"permitId"`
	DispatchID string `json:"dispatchId"`
	BodyDigest string `json:"bodyDigest"`
}

func (s *Service) AdmitTargetDispatch(ctx context.Context, leaseID, gateway string, input DispatchAdmission) (*TargetDecision, error) {
	if input.Verb != "update" && !((input.Verb == "create" || input.Verb == "get") && input.Subresource == "exec" && input.Resource == "pods" && input.Group == "") {
		return nil, ErrAccessDenied
	}
	decision, err := s.AuthorizeTarget(ctx, leaseID, input.TargetRequest)
	if err != nil {
		return nil, err
	}
	fence := store.ExecutionFence{ExecutionID: input.ExecutionID, WorkerID: decision.Constraints.WorkerID, Generation: input.Generation}
	if err := s.Store.AdmitGatewayDispatch(ctx, fence, leaseID, input.PermitID, input.DispatchID, input.BodyDigest, gateway); err != nil {
		return nil, err
	}
	return decision, nil
}

// AuthorizeTarget always reads current business state. A replay key cannot cache
// an allow decision across revocation, credential rotation or a new claim.
func (s *Service) AuthorizeTarget(ctx context.Context, leaseID string, request TargetRequest) (*TargetDecision, error) {
	lease, err := s.Store.GetTargetAccessLease(ctx, leaseID)
	if err != nil {
		return nil, err
	}
	if lease.ExecutionID != request.ExecutionID || lease.ClusterID != request.ClusterID || lease.RevokedAt.Valid || !lease.ExpiresAt.After(time.Now()) {
		return nil, ErrAccessDenied
	}
	claim, err := s.Store.GetCanonicalExecution(ctx, lease.ExecutionID)
	if err != nil {
		return nil, err
	}
	if claim.ExecutorType != "cluster_tool" || claim.Fence.Generation != request.Generation || claim.SpecDigest != request.SpecDigest {
		return nil, store.ErrExecutionClaimConflict
	}
	var bound executionworker.ClusterLeaseConstraints
	if json.Unmarshal([]byte(lease.Constraints), &bound) != nil || bound.ActorID != claim.ActorID || bound.WorkerID != claim.Fence.WorkerID || bound.ClaimGeneration != claim.Fence.Generation || bound.SpecDigest != claim.SpecDigest || bound.CredentialVersion != claim.CredentialVersion || bound.Group != request.Group || bound.Resource != request.Resource || bound.Subresource != request.Subresource || bound.Namespace != request.Namespace || bound.Name != request.Name || bound.InvolvedUID != request.InvolvedUID || !slices.Contains(bound.Verbs, request.Verb) {
		return nil, ErrAccessDenied
	}
	if bound.Subresource == "exec" {
		// The Gateway must re-read the live Pod before asking, so an empty
		// container instance or a changed Pod UID/container/argv is denied.
		if (request.Verb != "create" && request.Verb != "get") || bound.PodUID == "" || bound.PodUID != request.PodUID || bound.Container == "" || bound.Container != request.Container || bound.ContainerID == "" || bound.ContainerID != request.ContainerID || bound.ArgvDigest == "" || bound.ArgvDigest != request.ArgvDigest {
			return nil, ErrAccessDenied
		}
	}
	if err := s.checkAccess(ctx, claim); err != nil {
		return nil, err
	}
	// Authorization may involve remote stores. Recheck revocation after those
	// reads rather than returning the earlier lease snapshot as current.
	current, err := s.Store.GetTargetAccessLease(ctx, leaseID)
	if err != nil {
		return nil, err
	}
	if current.Revision != lease.Revision || current.RevokedAt.Valid || !current.ExpiresAt.After(time.Now()) || !claim.LeaseUntil.After(time.Now()) {
		return nil, ErrAccessDenied
	}
	until := lease.ExpiresAt
	if claim.LeaseUntil.Before(until) {
		until = claim.LeaseUntil
	}
	return &TargetDecision{LeaseID: leaseID, ExpiresAt: until, Constraints: bound}, nil
}
