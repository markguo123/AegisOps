package executioncontrol

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"reflect"
)

// TargetRequest contains request facts, never caller-selected authorization.
// For pods/exec the caller also supplies the live Pod UID, resolved container,
// its current container instance and the argv digest it is about to send.
type TargetRequest struct {
	SecretRead     bool   `json:"secretRead,omitempty"`
	Operation      bool   `json:"operation,omitempty"`
	Ordinal        int    `json:"ordinal,omitempty"`
	RequestDigest  string `json:"requestDigest,omitempty"`
	ScanRead       bool   `json:"scanRead,omitempty"`
	StructuredRead bool   `json:"structuredRead,omitempty"`
	ExecutionID    string `json:"executionId"`
	Generation     int64  `json:"claimGeneration"`
	SpecDigest     string `json:"specDigest"`
	ClusterID      string `json:"clusterId"`
	Group          string `json:"group"`
	Resource       string `json:"resource"`
	Version        string `json:"version,omitempty"`
	Subresource    string `json:"subresource,omitempty"`
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	Verb           string `json:"verb"`
	InvolvedUID    string `json:"involvedUid,omitempty"`
	PodUID         string `json:"podUid,omitempty"`
	Container      string `json:"container,omitempty"`
	ContainerID    string `json:"containerId,omitempty"`
	ArgvDigest     string `json:"argvDigest,omitempty"`
	// 受控只读请求集（v3）事实：Gateway 从实际 HTTP 请求解析，API 按冻结规则复核。
	RequestSetVersion int                     `json:"requestSetVersion,omitempty"`
	Method            string                  `json:"method,omitempty"`
	Path              string                  `json:"path,omitempty"`
	RuleID            string                  `json:"ruleId,omitempty"`
	LabelSelector     string                  `json:"labelSelector,omitempty"`
	FieldSelector     string                  `json:"fieldSelector,omitempty"`
	Limit             int                     `json:"limit,omitempty"`
	Continue          string                  `json:"continue,omitempty"`
	ParentFacts       *requestset.ParentFacts `json:"parentFacts,omitempty"`
}

type TargetDecision struct {
	CreateInputs   map[string]model.CreateSecretInput      `json:"createInputs,omitempty"`
	SecretConsumer *model.SecretConsumer                   `json:"secretConsumer,omitempty"`
	LeaseID        string                                  `json:"leaseId"`
	ExpiresAt      time.Time                               `json:"expiresAt"`
	Constraints    executionworker.ClusterLeaseConstraints `json:"constraints"`
}

type DispatchAdmission struct {
	TargetRequest
	PermitID   string `json:"permitId"`
	DispatchID string `json:"dispatchId"`
	BodyDigest string `json:"bodyDigest"`
	Completed  bool   `json:"completed,omitempty"`
	Succeeded  bool   `json:"succeeded,omitempty"`
}

func (s *Service) AdmitTargetDispatch(ctx context.Context, leaseID, gateway string, input DispatchAdmission) (*TargetDecision, error) {
	if input.SecretRead {
		decision, err := s.AuthorizeTarget(ctx, leaseID, input.TargetRequest)
		if err != nil {
			return nil, err
		}
		if decision.Constraints.SecretRead == nil || decision.Constraints.SecretRead.Info || input.BodyDigest != input.SpecDigest {
			return nil, ErrAccessDenied
		}
		if err := s.Store.AdmitGatewayDispatch(ctx, store.ExecutionFence{ExecutionID: input.ExecutionID, WorkerID: decision.Constraints.WorkerID, Generation: input.Generation}, leaseID, input.PermitID, input.DispatchID, input.BodyDigest, gateway); err != nil {
			return nil, err
		}
		return decision, nil
	}
	if input.Operation {
		decision, err := s.AuthorizeTarget(ctx, leaseID, input.TargetRequest)
		if err != nil {
			return nil, err
		}
		if decision.Constraints.Operation == nil || decision.Constraints.Operation.Prepare || input.Method == "GET" || input.BodyDigest != input.RequestDigest {
			return nil, ErrAccessDenied
		}
		source, ok := s.Store.(store.GatewayOperationDispatchStore)
		if !ok {
			return nil, ErrAccessDenied
		}
		fence := store.ExecutionFence{ExecutionID: input.ExecutionID, WorkerID: decision.Constraints.WorkerID, Generation: input.Generation}
		if input.Completed {
			err = source.CompleteGatewayOperationRequest(ctx, fence, input.PermitID, gateway, input.Ordinal, input.BodyDigest, input.Succeeded)
		} else {
			err = source.AdmitGatewayOperationRequest(ctx, fence, leaseID, input.PermitID, input.DispatchID, input.Ordinal, input.BodyDigest, gateway)
		}
		if err != nil {
			return nil, err
		}
		return decision, nil
	}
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

// authorizeRequestSet 按冻结的受控只读请求集复核一个实际请求。
// 发现规则只授予元数据路径；所有业务读取都必须精确命中 primary 规则。
func (s *Service) authorizeRequestSet(ctx context.Context, claim *store.CanonicalExecutionClaim, revision int64, leaseID string, bound executionworker.ClusterLeaseConstraints, request TargetRequest) error {
	if request.Subresource == "log" || request.Group == "" && request.Resource == "configmaps" {
		return ErrAccessDenied
	}
	if bound.RequestSetVersion != requestset.Version || request.RequestSetVersion != bound.RequestSetVersion ||
		request.Method != "GET" || bound.ActorID != claim.ActorID || bound.WorkerID != claim.Fence.WorkerID ||
		bound.ClaimGeneration != claim.Fence.Generation || bound.SpecDigest != claim.SpecDigest ||
		bound.CredentialVersion != claim.CredentialVersion || len(bound.Requests) == 0 {
		return ErrAccessDenied
	}
	set := requestset.Set{RequestSetVersion: bound.RequestSetVersion, Requests: bound.Requests}
	if err := set.Validate(); err != nil {
		return ErrAccessDenied
	}
	facts := requestset.Request{Method: request.Method, Path: request.Path, Group: request.Group, Version: request.Version,
		Resource: request.Resource, Subresource: request.Subresource, Namespace: request.Namespace, Name: request.Name,
		Verb: request.Verb, LabelSelector: request.LabelSelector, FieldSelector: request.FieldSelector,
		Limit: request.Limit, Continue: request.Continue, ParentFacts: request.ParentFacts}
	rule := set.Find(facts)
	if rule == nil || request.RuleID != "" && request.RuleID != rule.ID {
		return ErrAccessDenied
	}
	if facts.Continue != "" && !s.reservePage(leaseID) {
		return ErrAccessDenied
	}
	if err := s.checkAccess(ctx, claim); err != nil {
		return err
	}
	current, err := s.Store.GetTargetAccessLease(ctx, leaseID)
	if err != nil {
		return err
	}
	if current.Revision != revision || current.RevokedAt.Valid || !current.ExpiresAt.After(time.Now()) || !claim.LeaseUntil.After(time.Now()) {
		return ErrAccessDenied
	}
	return nil
}

// reservePage 以租约为单位限制分页预算，防止无限翻页绕过冻结范围。
func (s *Service) reservePage(leaseID string) bool {
	s.pageMu.Lock()
	defer s.pageMu.Unlock()
	if s.pageCount == nil {
		s.pageCount = map[string]int{}
	}
	s.pageCount[leaseID]++
	return s.pageCount[leaseID] <= requestset.MaxPageBudget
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
	if json.Unmarshal([]byte(lease.Constraints), &bound) != nil {
		return nil, ErrAccessDenied
	}
	if request.SecretRead != (bound.SecretRead != nil) {
		return nil, ErrAccessDenied
	}
	if bound.SecretRead != nil {
		return s.authorizeSecretRead(ctx, claim, lease, bound, request)
	}
	if request.Operation != (bound.Operation != nil) {
		return nil, ErrAccessDenied
	}
	if bound.Operation != nil {
		target, err := executionworker.DecodeOperation(claim.ExecutionSpec)
		if err != nil || !reflect.DeepEqual(target, *bound.Operation) || request.ScanRead || request.StructuredRead || request.RequestSetVersion != 0 || bound.ActorID != claim.ActorID || bound.WorkerID != claim.Fence.WorkerID || bound.SpecDigest != claim.SpecDigest || bound.ClaimGeneration != claim.Fence.Generation || bound.CredentialVersion != claim.CredentialVersion {
			return nil, ErrAccessDenied
		}
		if target.Create != nil && !s.CreateConfig.Enabled {
			return nil, ErrAccessDenied
		}
		facts, err := target.Check(request.Method, request.Path)
		if err != nil {
			return nil, ErrAccessDenied
		}
		if !target.Prepare && request.Method != "GET" {
			if request.Ordinal < 0 || request.Ordinal >= len(target.Requests) {
				return nil, ErrAccessDenied
			}
			planned := target.Requests[request.Ordinal]
			if request.Method != planned.Method || request.Path != planned.URI || request.RequestDigest != operationplan.Digest(planned) {
				return nil, ErrAccessDenied
			}
		}
		if err := s.checkAccess(ctx, claim); err != nil {
			return nil, err
		}
		if err := s.Checker.Authorizer.Authorize(ctx, claim.ActorID, target.AuthorizationTarget(facts)); err != nil {
			return nil, accessError(err)
		}
		current, err := s.Store.GetTargetAccessLease(ctx, leaseID)
		if err != nil || current.Revision != lease.Revision || current.RevokedAt.Valid || !current.ExpiresAt.After(time.Now()) || !claim.LeaseUntil.After(time.Now()) {
			return nil, ErrAccessDenied
		}
		until := lease.ExpiresAt
		if claim.LeaseUntil.Before(until) {
			until = claim.LeaseUntil
		}
		decision := &TargetDecision{LeaseID: leaseID, ExpiresAt: until, Constraints: bound}
		if target.Create != nil && !target.Prepare && (request.Path == "/_create_input" || request.Method != "GET") {
			keys, err := target.AskInputs()
			if err != nil {
				return nil, ErrAccessDenied
			}
			if len(keys) > 0 {
				source, ok := s.Store.(store.CreateInputStore)
				if !ok {
					return nil, ErrAccessDenied
				}
				inputs, err := source.ReadCreateInputs(ctx, claim.ExecutionID)
				if err != nil {
					return nil, err
				}
				for _, key := range keys {
					input, ok := inputs[key]
					if !ok || input.ActorID != claim.ActorID || input.SessionID != claim.SessionID {
						return nil, store.ErrSecretConsumerNotReady
					}
				}
				decision.CreateInputs = inputs
			}
		}
		return decision, nil
	}
	if request.ScanRead != (bound.ScanRead != nil) {
		return nil, ErrAccessDenied
	}
	if bound.ScanRead != nil {
		frozen, err := executionworker.DecodeScanRead(claim.ExecutionSpec)
		if err != nil || !executionworker.EqualScanRead(frozen, *bound.ScanRead) || request.StructuredRead || request.RequestSetVersion != 0 || bound.WorkerID != claim.Fence.WorkerID || bound.ActorID != claim.ActorID || bound.SpecDigest != claim.SpecDigest || bound.ClaimGeneration != claim.Fence.Generation || bound.CredentialVersion != claim.CredentialVersion {
			return nil, ErrAccessDenied
		}
		target, _, err := frozen.RequestTarget(request.Method, request.Path)
		if err != nil {
			return nil, ErrAccessDenied
		}
		if err := s.checkAccess(ctx, claim); err != nil {
			return nil, err
		}
		if err := s.Checker.Authorizer.Authorize(ctx, claim.ActorID, target); err != nil {
			return nil, accessError(err)
		}
		if target.Subresource == "log" {
			target.Subresource = ""
			target.Actions = []string{"read"}
			if err := s.Checker.Authorizer.Authorize(ctx, claim.ActorID, target); err != nil {
				return nil, accessError(err)
			}
		}
		current, err := s.Store.GetTargetAccessLease(ctx, leaseID)
		if err != nil || current.Revision != lease.Revision || current.RevokedAt.Valid || !current.ExpiresAt.After(time.Now()) || !claim.LeaseUntil.After(time.Now()) {
			return nil, ErrAccessDenied
		}
		until := lease.ExpiresAt
		if claim.LeaseUntil.Before(until) {
			until = claim.LeaseUntil
		}
		return &TargetDecision{LeaseID: leaseID, ExpiresAt: until, Constraints: bound}, nil
	}
	if request.StructuredRead != (bound.StructuredRead != nil) {
		return nil, ErrAccessDenied
	}
	if bound.StructuredRead != nil {
		target, decodeErr := executionworker.DecodeResourceRead(claim.ExecutionSpec)
		if decodeErr != nil || target != *bound.StructuredRead || request.Method != "GET" || request.Path != target.Query.URI(target.Tool) || request.RequestSetVersion != 0 || bound.ActorID != claim.ActorID || bound.WorkerID != claim.Fence.WorkerID || bound.ClaimGeneration != claim.Fence.Generation || bound.SpecDigest != claim.SpecDigest || bound.CredentialVersion != claim.CredentialVersion {
			return nil, ErrAccessDenied
		}
		if err := s.checkAccess(ctx, claim); err != nil {
			return nil, err
		}
		current, err := s.Store.GetTargetAccessLease(ctx, leaseID)
		if err != nil || current.Revision != lease.Revision || current.RevokedAt.Valid || !current.ExpiresAt.After(time.Now()) {
			return nil, ErrAccessDenied
		}
		return &TargetDecision{LeaseID: leaseID, ExpiresAt: lease.ExpiresAt, Constraints: bound}, nil
	}
	if bound.RequestSetVersion != 0 {
		if err := s.authorizeRequestSet(ctx, claim, lease.Revision, leaseID, bound, request); err != nil {
			return nil, err
		}
		until := lease.ExpiresAt
		if claim.LeaseUntil.Before(until) {
			until = claim.LeaseUntil
		}
		return &TargetDecision{LeaseID: leaseID, ExpiresAt: until, Constraints: bound}, nil
	}
	if bound.ActorID != claim.ActorID || bound.WorkerID != claim.Fence.WorkerID || bound.ClaimGeneration != claim.Fence.Generation || bound.SpecDigest != claim.SpecDigest || bound.CredentialVersion != claim.CredentialVersion || bound.Group != request.Group || bound.Resource != request.Resource || bound.Subresource != request.Subresource || bound.Namespace != request.Namespace || bound.Name != request.Name || bound.InvolvedUID != request.InvolvedUID || !slices.Contains(bound.Verbs, request.Verb) {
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
