package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type ExecutionSpec struct {
	ExecutionID, TaskID, RunID, ToolCallID, SessionID         string
	ApprovalID, ActorID, ExecutorType, ToolName, ToolVersion  string
	Arguments, Target, IdentityRef, OutputPolicy, ContentRefs string
	CredentialVersion, SpecDigest                             string
	// Frozen origin, goal version and step binding. ApprovalKind is "human"
	// (default) for TaskApproval rows and "auto_read" for a server-verifiable
	// read-only policy decision.
	OriginType, OriginID, GoalID, StepID, ApprovalKind string
	GoalVersion                                        int64
}

type ExecutionFence struct {
	ExecutionID, WorkerID string
	Generation            int64
}

type CanonicalExecutionClaim struct {
	ExecutionSpec
	Fence                      ExecutionFence
	LeaseUntil                 time.Time
	Revision                   int64
	PreviousStatus, DispatchID string
	Recovery                   bool
}

type CanonicalExecutionStore interface {
	ClaimExecutionRecovery(context.Context, string, string, time.Duration) (*CanonicalExecutionClaim, error)
	SubmitExecutionReconciliation(context.Context, ExecutionFence, string, []ExecutionObservation, []string, ReconciliationConclusion) error
	CreateCanonicalExecution(context.Context, ExecutionSpec, string) error
	ClaimCanonicalExecution(context.Context, string, string, time.Duration) (*CanonicalExecutionClaim, error)
	RenewCanonicalExecution(context.Context, ExecutionFence, time.Duration) (time.Time, error)
	IssueExecutionPermit(context.Context, ExecutionFence, string, string, string) (*ExecutionPermit, error)
	ConsumeExecutionPermit(context.Context, ExecutionFence, string, string) (*ExecutionPermit, error)
	GetExecutionPermit(context.Context, string, string) (*ExecutionPermit, error)
	StartCanonicalExecution(context.Context, ExecutionFence, string, string, string, string) error
	SubmitExecutionResult(context.Context, ExecutionFence, ExecutionResult) (*ExecutionResult, error)
	AppendExecutionEvent(context.Context, ExecutionFence, ExecutionEvent) (*ExecutionEvent, error)
}

var _ CanonicalExecutionStore = (*dbStore)(nil)

func executionNow() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }

func optionalExecutionText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// CreateCanonicalExecution accepts only API-validated, normalized and redacted fields or safe references.
// Auto read-only executions must use CreateAutoReadExecution with a verifiable
// server-side policy decision instead of a fabricated human approval.
func (s *dbStore) CreateCanonicalExecution(ctx context.Context, spec ExecutionSpec, status string) error {
	if status != "pending_approval" && status != "approved" {
		return fmt.Errorf("invalid canonical execution status")
	}
	if spec.ApprovalKind == "auto_read" {
		return fmt.Errorf("auto read-only execution requires a policy decision")
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		return s.createCanonicalExecutionTx(ctx, tx, spec, status)
	})
}

const canonicalClaimPredicate = `executor_type=? AND (status='approved' OR
 (status='claimed' AND lease_until<=? AND NOT EXISTS (SELECT 1 FROM execution_permits
 WHERE execution_permits.execution_id=executions.execution_id AND consumed_at IS NOT NULL)))`

func (s *dbStore) ClaimCanonicalExecution(ctx context.Context, executorType, workerID string, lease time.Duration) (*CanonicalExecutionClaim, error) {
	return s.claimExecution(ctx, executorType, workerID, lease, false)
}

const recoveryClaimPredicate = "executor_type=? AND lease_until<=? AND NOT EXISTS (SELECT 1 FROM execution_results rr WHERE rr.execution_id=executions.execution_id AND rr.result_id LIKE 'reconciliation-%' AND rr.status='needs_review') AND (status IN ('running','canceling','needs_review') OR (status='claimed' AND EXISTS (SELECT 1 FROM execution_permits WHERE execution_permits.execution_id=executions.execution_id AND consumed_at IS NOT NULL)))"

func (s *dbStore) ClaimExecutionRecovery(ctx context.Context, executorType, workerID string, lease time.Duration) (*CanonicalExecutionClaim, error) {
	return s.claimExecution(ctx, executorType, workerID, lease, true)
}

func (s *dbStore) claimExecution(ctx context.Context, executorType, workerID string, lease time.Duration, recovery bool) (*CanonicalExecutionClaim, error) {
	if workerID == "" || executorType == "" || lease < time.Millisecond {
		return nil, fmt.Errorf("invalid execution claim")
	}
	var claim *CanonicalExecutionClaim
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		claim, err = s.claimExecutionTx(ctx, tx, executorType, workerID, lease, recovery, nil)
		return err
	})
	if err != nil {
		var sqliteErr interface{ Code() int }
		if s.dialect.name() == "sqlite" && errors.As(err, &sqliteErr) {
			switch sqliteErr.Code() & 0xff {
			case 5, 6:
				return nil, ErrExecutionClaimConflict
			}
		}
		return nil, err
	}
	return claim, nil
}

// claimExecutionTx is shared by local Workers and atomic internal API receipts.
func (s *dbStore) claimExecutionTx(ctx context.Context, tx *sql.Tx, executorType, workerID string, lease time.Duration, recovery bool, capabilities []ExecutionCapability) (*CanonicalExecutionClaim, error) {
	now := executionNow()
	predicate, nextStatus := canonicalClaimPredicate, "claimed"
	if recovery {
		predicate, nextStatus = recoveryClaimPredicate, "needs_review"
	}
	selectPredicate := predicate
	queryArgs := []any{executorType, now}
	if len(capabilities) > 0 {
		selectPredicate += " AND ("
		for i, capability := range capabilities {
			if i > 0 {
				selectPredicate += " OR "
			}
			if s.dialect.name() == "mysql" {
				selectPredicate += "(CAST(tool_name AS BINARY)=CAST(? AS BINARY) AND CAST(tool_version AS BINARY)=CAST(? AS BINARY))"
			} else {
				selectPredicate += "(tool_name=? AND tool_version=?)"
			}
			queryArgs = append(queryArgs, capability.ToolName, capability.ToolVersion)
		}
		selectPredicate += ")"
	}
	query := `SELECT execution_id, COALESCE(task_id,''), COALESCE(run_id,''), COALESCE(tool_call_id,''), COALESCE(session_id,''),
 approval_id,actor_id,executor_type,tool_name,tool_version,arguments,target,identity_ref,output_policy,content_refs,
 credential_version,spec_digest,claim_generation,revision,status,COALESCE(dispatch_id,(SELECT dispatch_id FROM execution_permits WHERE execution_id=executions.execution_id AND consumed_at IS NOT NULL LIMIT 1),''),
 COALESCE(origin_type,''),COALESCE(origin_id,''),COALESCE(goal_id,''),goal_version,COALESCE(step_id,''),approval_kind FROM executions WHERE ` + selectPredicate + ` ORDER BY created_at, execution_id LIMIT 1`
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE SKIP LOCKED"
	}
	candidate := &CanonicalExecutionClaim{Recovery: recovery, LeaseUntil: now.Add(lease).Truncate(time.Millisecond)}
	spec := &candidate.ExecutionSpec
	err := tx.QueryRowContext(ctx, query, queryArgs...).Scan(&spec.ExecutionID, &spec.TaskID, &spec.RunID, &spec.ToolCallID, &spec.SessionID,
		&spec.ApprovalID, &spec.ActorID, &spec.ExecutorType, &spec.ToolName, &spec.ToolVersion, &spec.Arguments, &spec.Target, &spec.IdentityRef, &spec.OutputPolicy, &spec.ContentRefs,
		&spec.CredentialVersion, &spec.SpecDigest, &candidate.Fence.Generation, &candidate.Revision, &candidate.PreviousStatus, &candidate.DispatchID,
		&spec.OriginType, &spec.OriginID, &spec.GoalID, &spec.GoalVersion, &spec.StepID, &spec.ApprovalKind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `UPDATE executions SET status=?, dispatch_id=COALESCE(NULLIF(?,''),dispatch_id), claimed_by=?, lease_until=?,
 claim_generation=claim_generation+1, revision=revision+1, updated_at=? WHERE execution_id=? AND claim_generation=? AND `+predicate,
		nextStatus, candidate.DispatchID, workerID, candidate.LeaseUntil, now, spec.ExecutionID, candidate.Fence.Generation, executorType, now); err != nil {
		return nil, err
	}
	candidate.Fence = ExecutionFence{spec.ExecutionID, workerID, candidate.Fence.Generation + 1}
	candidate.Revision++
	return candidate, nil
}

func executionAffected(conflict error, exec func(context.Context, string, ...any) (sql.Result, error), ctx context.Context, query string, args ...any) error {
	result, err := exec(ctx, query, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return conflict
	}
	return nil
}

func (s *dbStore) lockCanonicalExecution(ctx context.Context, tx *sql.Tx, fence ExecutionFence) (string, string, sql.NullTime, error) {
	query := `SELECT status,spec_digest,lease_until FROM executions WHERE execution_id=? AND claim_generation=? AND claimed_by=?`
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var status, digest string
	var until sql.NullTime
	err := tx.QueryRowContext(ctx, query, fence.ExecutionID, fence.Generation, fence.WorkerID).Scan(&status, &digest, &until)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrExecutionClaimConflict
	}
	return status, digest, until, err
}

func (s *dbStore) RenewCanonicalExecution(ctx context.Context, fence ExecutionFence, lease time.Duration) (time.Time, error) {
	if lease < time.Millisecond {
		return time.Time{}, fmt.Errorf("invalid execution lease")
	}
	var renewed time.Time
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		renewed, _, err = s.renewExecutionTx(ctx, tx, fence, lease)
		return err
	})
	if err != nil {
		return time.Time{}, err
	}
	return renewed, nil
}

func (s *dbStore) renewExecutionTx(ctx context.Context, tx *sql.Tx, fence ExecutionFence, lease time.Duration) (time.Time, bool, error) {
	status, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
	if err != nil {
		return time.Time{}, false, err
	}
	now := executionNow()
	if !until.Valid || !until.Time.After(now) || (status != "claimed" && status != "running" && status != "canceling" && status != "needs_review") {
		return time.Time{}, false, ErrExecutionClaimConflict
	}
	renewed := now.Add(lease).Truncate(time.Millisecond)
	err = executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `UPDATE executions SET lease_until=?,updated_at=?,revision=revision+1 WHERE execution_id=?`, renewed, now, fence.ExecutionID)
	return renewed, status == "canceling", err
}
