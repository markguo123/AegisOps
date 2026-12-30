// Package executioncontrol owns API-side execution authorization and mutations.
package executioncontrol

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"strings"
	"sync"
)

var ErrAccessDenied = errors.New("execution start authorization denied")

type Store interface {
	store.ExecutionViewStore
	store.ReconciliationAPIStore
	store.GatewayDispatchStore
	store.ExecutionResultAPIStore
	store.ExecutionPermitAPIStore
	store.TargetAccessLeaseStore
	CreateAutoReadExecution(context.Context, store.ExecutionSpec, store.AutoReadDecision) error
	GetAutoReadDecision(context.Context, string) (*store.AutoReadDecision, error)
	GetCanonicalExecution(context.Context, string) (*store.CanonicalExecutionClaim, error)
	GetExecutionStartState(context.Context, string) (*store.ExecutionStartState, error)
	GetApproval(context.Context, string) (*store.TaskApproval, error)
	Users() store.UserStore
}
type Service struct {
	CreateConfig   config.CreateConfig
	SecretAccess   string
	Store          Store
	Checker        executionworker.ClusterAuthorizationChecker
	Versions       executionworker.CredentialVersionSource
	PodExecDenyOps []string
	pageMu         sync.Mutex
	pageCount      map[string]int
}

func NewClusterService(db Store, authorizer executionworker.ClusterAuthorizer, versions executionworker.CredentialVersionSource) (*Service, error) {
	if db == nil || authorizer == nil || versions == nil {
		return nil, errors.New("execution control dependencies unavailable")
	}
	resolver := executionworker.ClusterLeaseResolver{Store: db, Authorizer: authorizer, Credentials: versions}
	source := executionworker.StoreStartReviewSource{Store: db, ResolveTargetLease: resolver.Resolve}
	return &Service{Store: db, Versions: versions, Checker: executionworker.ClusterAuthorizationChecker{Source: source, Authorizer: authorizer}}, nil
}

func (s *Service) checkAccess(ctx context.Context, claim *store.CanonicalExecutionClaim) error {
	allowed, err := s.Checker.CheckAccess(ctx, *claim)
	if err != nil {
		return accessError(err)
	}
	if !allowed.Allowed {
		return ErrAccessDenied
	}
	var target struct {
		ClusterID string `json:"clusterId"`
	}
	if json.Unmarshal([]byte(claim.Target), &target) != nil || s.Versions == nil {
		return ErrAccessDenied
	}
	version, err := s.Versions.ExecutionVersion(ctx, target.ClusterID)
	if err != nil {
		return accessError(err)
	}
	if version != claim.CredentialVersion {
		return ErrAccessDenied
	}
	return nil
}
func (s *Service) ConsumePermit(ctx context.Context, key store.ExecutionRequestKey, holder, executorType, executionID string, generation int64, digest, permitID, dispatchID string, gateway bool) (*store.ExecutionAPIReceipt, error) {
	if receipt, err := s.Store.ReadExecutionRequest(ctx, key); err != nil || receipt != nil {
		return receipt, err
	}
	claim, err := s.Store.GetCanonicalExecution(ctx, executionID)
	if err != nil {
		return nil, err
	}
	if claim.Fence.Generation != generation || claim.SpecDigest != digest || (!gateway && (claim.Fence.WorkerID != holder || claim.ExecutorType != executorType)) || (gateway && claim.ExecutorType != "cluster_tool") {
		return nil, store.ErrExecutionClaimConflict
	}
	if err := s.checkAccess(ctx, claim); err != nil {
		return nil, err
	}
	return s.Store.ConsumeExecutionPermitRequest(ctx, key, claim.Fence, permitID, dispatchID)
}
func (s *Service) RecordStarted(ctx context.Context, key store.ExecutionRequestKey, holder, executorType, executionID string, generation int64, permitID, dispatchID string) (*store.ExecutionAPIReceipt, error) {
	if receipt, err := s.Store.ReadExecutionRequest(ctx, key); err != nil || receipt != nil {
		return receipt, err
	}
	claim, err := s.Store.GetCanonicalExecution(ctx, executionID)
	if err != nil {
		return nil, err
	}
	if claim.Fence.Generation != generation || claim.Fence.WorkerID != holder || claim.ExecutorType != executorType {
		return nil, store.ErrExecutionClaimConflict
	}
	if err := s.checkAccess(ctx, claim); err != nil {
		return nil, err
	}
	return s.Store.StartExecutionRequest(ctx, key, claim.Fence, permitID, dispatchID)
}
func (s *Service) IssueStartPermit(ctx context.Context, key store.ExecutionRequestKey, holder, executorType, id string, generation int64, digest string) (*store.ExecutionAPIReceipt, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("execution control unavailable")
	}
	if receipt, err := s.Store.ReadExecutionRequest(ctx, key); err != nil || receipt != nil {
		return receipt, err
	}
	claim, err := s.Store.GetCanonicalExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	if holder == "" || claim.Fence.WorkerID != holder || claim.Fence.Generation != generation || claim.ExecutorType != executorType || claim.SpecDigest != digest {
		return nil, store.ErrExecutionClaimConflict
	}
	authorization, err := s.Checker.CheckStart(ctx, *claim)
	if err != nil {
		return nil, accessError(err)
	}
	if !authorization.Allowed {
		return nil, ErrAccessDenied
	}
	return s.Store.IssueExecutionPermitRequest(ctx, key, claim.Fence, rand.Text(), digest, authorization.TargetLeaseRef)
}

func accessError(err error) error {
	if errors.Is(err, executionworker.ErrCredentialVersionChanged) || errors.Is(err, authz.ErrInvalid) || errors.Is(err, store.ErrNotFound) || strings.HasPrefix(err.Error(), "SCOPE_DENIED:") || strings.HasPrefix(err.Error(), "ACTION_DENIED:") || strings.HasPrefix(err.Error(), "POLICY_DENIED:") {
		return ErrAccessDenied
	}
	return err
}
