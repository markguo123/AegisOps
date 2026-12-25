package store

import (
	"context"
	"database/sql"
)

// GetCanonicalExecution reads frozen fields and current fencing state. Internal
// services use the database snapshot instead of accepting ExecutionSpec from a
// Gateway or Worker as an authority for another execution.
func (s *dbStore) GetCanonicalExecution(ctx context.Context, id string) (*CanonicalExecutionClaim, error) {
	var claim CanonicalExecutionClaim
	spec := &claim.ExecutionSpec
	var worker sql.NullString
	var lease sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT execution_id,COALESCE(task_id,''),COALESCE(run_id,''),COALESCE(tool_call_id,''),COALESCE(session_id,''),approval_id,actor_id,executor_type,tool_name,tool_version,arguments,target,identity_ref,output_policy,content_refs,credential_version,spec_digest,claim_generation,revision,status,COALESCE(dispatch_id,''),claimed_by,lease_until,COALESCE(origin_type,''),COALESCE(origin_id,''),COALESCE(goal_id,''),goal_version,COALESCE(step_id,''),approval_kind FROM executions WHERE execution_id=?`, id).Scan(
		&spec.ExecutionID, &spec.TaskID, &spec.RunID, &spec.ToolCallID, &spec.SessionID, &spec.ApprovalID, &spec.ActorID, &spec.ExecutorType, &spec.ToolName, &spec.ToolVersion, &spec.Arguments, &spec.Target, &spec.IdentityRef, &spec.OutputPolicy, &spec.ContentRefs, &spec.CredentialVersion, &spec.SpecDigest, &claim.Fence.Generation, &claim.Revision, &claim.PreviousStatus, &claim.DispatchID, &worker, &lease, &spec.OriginType, &spec.OriginID, &spec.GoalID, &spec.GoalVersion, &spec.StepID, &spec.ApprovalKind)
	if err != nil {
		return nil, mapErr(err, "get canonical execution")
	}
	claim.Fence.ExecutionID = spec.ExecutionID
	claim.Fence.WorkerID = worker.String
	claim.LeaseUntil = lease.Time
	return &claim, nil
}
