package store

import (
	"context"
	"database/sql"
)

type ExecutionStartState struct {
	Status, CredentialVersion, SpecDigest, ActorID, ApprovalID string
	ApprovalKind, OriginType, OriginID, GoalID, StepID         string
	GoalVersion                                                int64
	ClaimGeneration                                            int64
	ClaimedBy, TaskID, RunID, SessionID                        sql.NullString
	LeaseUntil                                                 sql.NullTime
}

func (s *dbStore) GetExecutionStartState(ctx context.Context, id string) (*ExecutionStartState, error) {
	var state ExecutionStartState
	err := s.db.QueryRowContext(ctx, "SELECT status,claim_generation,claimed_by,lease_until,credential_version,spec_digest,actor_id,approval_id,task_id,run_id,session_id,approval_kind,COALESCE(origin_type,''),COALESCE(origin_id,''),COALESCE(goal_id,''),goal_version,COALESCE(step_id,'') FROM executions WHERE execution_id=?", id).
		Scan(&state.Status, &state.ClaimGeneration, &state.ClaimedBy, &state.LeaseUntil, &state.CredentialVersion, &state.SpecDigest, &state.ActorID, &state.ApprovalID, &state.TaskID, &state.RunID, &state.SessionID, &state.ApprovalKind, &state.OriginType, &state.OriginID, &state.GoalID, &state.GoalVersion, &state.StepID)
	if err != nil {
		return nil, mapErr(err, "get execution start state")
	}
	return &state, nil
}
