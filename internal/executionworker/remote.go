package executionworker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type remoteLedger struct {
	api          *controlclient.Client
	capabilities []controlclient.Capability
}

// NewRemote runs the same dispatch and recovery loop using Platform API
// authorization and fencing. The caller supplies the workload mTLS client.
func NewRemote(api *controlclient.Client, capabilities []controlclient.Capability, dispatcher Dispatcher, cfg Config) (*Worker, error) {
	if api == nil || len(capabilities) == 0 || cfg.Lease != 0 && cfg.Lease != 30*time.Second {
		return nil, errors.New("remote worker requires API capabilities and the 30s API lease")
	}
	ledger := remoteLedger{api: api, capabilities: append([]controlclient.Capability(nil), capabilities...)}
	return newWorker(ledger, ledger.claim, ledger.start, dispatcher, cfg)
}

func (l remoteLedger) claim(ctx context.Context, executor, instance string, _ time.Duration) (*store.CanonicalExecutionClaim, error) {
	receipt, err := l.api.Claim(ctx, newID(), instance, executor, l.capabilities, 20)
	if err != nil || receipt == nil {
		return nil, remoteError(err)
	}
	var wire struct {
		ExecutionID, TaskID, RunID, ToolCallID, SessionID                                 string
		ApprovalID, ActorID, ExecutorType, ToolName, ToolVersion                          string
		CredentialVersion, SpecDigest, OriginType, OriginID, GoalID, StepID, ApprovalKind string
		GoalVersion                                                                       int64
		Arguments, Target, IdentityRef, OutputPolicy, ContentRefs                         json.RawMessage
	}
	if err := json.Unmarshal(receipt.ExecutionSpec, &wire); err != nil {
		return nil, err
	}
	if wire.ExecutionID == "" || wire.SpecDigest == "" || wire.ExecutorType != executor {
		return nil, errors.New("invalid execution specification in API claim")
	}
	spec := store.ExecutionSpec{
		ExecutionID: wire.ExecutionID, TaskID: wire.TaskID, RunID: wire.RunID, ToolCallID: wire.ToolCallID, SessionID: wire.SessionID,
		ApprovalID: wire.ApprovalID, ActorID: wire.ActorID, ExecutorType: wire.ExecutorType, ToolName: wire.ToolName, ToolVersion: wire.ToolVersion,
		CredentialVersion: wire.CredentialVersion, SpecDigest: wire.SpecDigest, OriginType: wire.OriginType, OriginID: wire.OriginID,
		GoalID: wire.GoalID, StepID: wire.StepID, ApprovalKind: wire.ApprovalKind, GoalVersion: wire.GoalVersion,
		Arguments: string(wire.Arguments), Target: string(wire.Target), IdentityRef: string(wire.IdentityRef),
		OutputPolicy: string(wire.OutputPolicy), ContentRefs: string(wire.ContentRefs),
	}
	return &store.CanonicalExecutionClaim{ExecutionSpec: spec, Fence: store.ExecutionFence{ExecutionID: spec.ExecutionID, WorkerID: instance, Generation: receipt.ClaimGeneration},
		LeaseUntil: receipt.LeaseUntil, Revision: receipt.Revision, Recovery: receipt.Recovery, DispatchID: receipt.DispatchID}, nil
}

func (l remoteLedger) start(ctx context.Context, claim store.CanonicalExecutionClaim) (*store.ExecutionPermit, error) {
	if claim.Recovery {
		return nil, store.ErrExecutionClaimConflict
	}
	id, gen, digest := claim.ExecutionID, claim.Fence.Generation, claim.SpecDigest
	key := newID()
	permit, err := l.api.IssueStartPermit(ctx, key, id, gen, digest)
	if err != nil {
		return nil, remoteError(err)
	}
	dispatch, key := newID(), newID()
	consumed, err := l.api.ConsumeStartPermit(ctx, key, id, permit.PermitID, dispatch, gen, digest)
	if err != nil && ctx.Err() == nil && retryableRemote(err) {
		consumed, err = l.api.ConsumeStartPermit(ctx, key, id, permit.PermitID, dispatch, gen, digest)
	}
	if err != nil {
		return nil, remoteError(err)
	}
	if err := l.api.Started(ctx, newID(), id, gen, permit.PermitID, dispatch); err != nil {
		return nil, remoteError(err)
	}
	return &store.ExecutionPermit{ExecutionID: id, PermitID: permit.PermitID, DispatchID: dispatch, SpecDigest: digest,
		ClaimGeneration: gen, ExpiresAt: permit.ExpiresAt, TargetLeaseRef: permit.TargetLeaseRef, ConsumedAt: sql.NullTime{Time: consumed.ConsumedAt, Valid: true}}, nil
}

func (l remoteLedger) RenewCanonicalExecution(ctx context.Context, fence store.ExecutionFence, _ time.Duration) (time.Time, error) {
	lease, err := l.api.Renew(ctx, newID(), fence.ExecutionID, fence.Generation)
	if err != nil {
		return time.Time{}, remoteError(err)
	}
	if lease.CancelRequested {
		return time.Time{}, store.ErrExecutionClaimConflict
	}
	return lease.LeaseUntil, nil
}

func (l remoteLedger) SubmitExecutionResult(ctx context.Context, fence store.ExecutionFence, result store.ExecutionResult) (*store.ExecutionResult, error) {
	var refs []string
	if err := json.Unmarshal([]byte(result.EvidenceRefs), &refs); err != nil {
		return nil, err
	}
	err := l.api.Result(ctx, result.ResultID, fence.ExecutionID, controlclient.Result{ID: result.ResultID, Generation: fence.Generation, Status: result.Status,
		Summary: json.RawMessage(result.Summary), EvidenceRefs: refs, OutputRef: result.OutputRef})
	if err != nil {
		return nil, remoteError(err)
	}
	return &result, nil
}

func (l remoteLedger) SubmitExecutionReconciliation(ctx context.Context, fence store.ExecutionFence, dispatch string, observations []store.ExecutionObservation, refs []string, conclusion store.ReconciliationConclusion) error {
	wire := make([]controlclient.Observation, len(observations))
	for i, observation := range observations {
		wire[i] = controlclient.Observation{ObservedAt: observation.ObservedAt, Source: observation.Source}
	}
	return remoteError(l.api.Reconcile(ctx, fmt.Sprintf("reconcile-%d", fence.Generation), fence.ExecutionID, fence.Generation, dispatch, string(conclusion), wire, refs))
}

func retryableRemote(err error) bool {
	var failure *controlclient.APIError
	return !errors.As(err, &failure) || failure.Retryable
}

func remoteError(err error) error {
	var failure *controlclient.APIError
	if errors.As(err, &failure) && failure.Status == http.StatusConflict {
		return store.ErrExecutionClaimConflict
	}
	return err
}
