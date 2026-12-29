package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type RuntimeAPIStore interface {
	ProposeRunHumanWrite(context.Context, ExecutionRequestKey, RunFence, ExecutionSpec, string, string) (*ControlAPIReceipt, error)
	ProposeRunAutoRead(context.Context, ExecutionRequestKey, RunFence, ExecutionSpec, AutoReadDecision) (*ControlAPIReceipt, error)
	ReadRunExecution(context.Context, RunFence, string) (*ExecutionView, error)
	WriteRunWaitingCheckpointRequest(context.Context, ExecutionRequestKey, RunFence, int64, string) (*ControlAPIReceipt, error)
	WriteRunCheckpointOptions(context.Context, ExecutionRequestKey, RunFence, RunCheckpointInput) (*ControlAPIReceipt, error)
	ReadExecutionRequest(context.Context, ExecutionRequestKey) (*ControlAPIReceipt, error)
	GetRunSnapshot(context.Context, string) (*RunClaim, error)
	ClaimRunRequest(context.Context, ExecutionRequestKey, string, time.Duration, bool, string) (*ControlAPIReceipt, error)
	RenewRunRequest(context.Context, ExecutionRequestKey, RunFence, time.Duration) (*ControlAPIReceipt, error)
	ReadRunCheckpoint(context.Context, RunFence) (*ControlAPIReceipt, error)
	WriteRunCheckpointRequest(context.Context, ExecutionRequestKey, RunFence, int64, string) (*ControlAPIReceipt, error)
	CompleteRunRequest(context.Context, ExecutionRequestKey, RunFence, int64, string, string, []string) (*ControlAPIReceipt, error)
}

// CancelRuntimeChatRun invalidates the worker lease and projects cancellation
// into the chat log in one transaction. The caller authorizes the session.
func (s *dbStore) CancelRuntimeChatRun(ctx context.Context, sessionID, ownerID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		owner, err := s.lockPersonalSource(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if owner != ownerID {
			return ErrRunClaimConflict
		}
		query := `SELECT r.run_id,r.revision FROM task_runs r WHERE r.session_id=? AND r.task_id IS NULL
			AND r.turn_id IS NOT NULL AND r.goal_id IS NULL
			AND r.status IN ('pending','claimed','running','waiting')
			AND EXISTS (SELECT 1 FROM sessions WHERE id=r.session_id AND user_id=? AND mode IN ('general','cluster'))`
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var runID string
		var revision int64
		err = tx.QueryRowContext(ctx, query, sessionID, ownerID).Scan(&runID, &revision)
		if err != nil {
			return mapErr(err, "cancel chat run")
		}
		now := executionNow()
		if _, err := tx.ExecContext(ctx, `UPDATE executions SET status='canceled', revision=revision+1,updated_at=?
			WHERE run_id=? AND session_id=? AND status IN ('pending_approval','approved')`, now, runID, sessionID); err != nil {
			return err
		}
		var dispatched int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE run_id=? AND session_id=?
			AND status NOT IN ('canceled','rejected','expired','superseded') AND NOT (approval_kind='auto_read' AND status IN ('succeeded','failed'))`, runID, sessionID).Scan(&dispatched); err != nil {
			return err
		}
		if dispatched != 0 {
			return ErrRunClaimConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_approvals SET status='superseded',revision=revision+1,updated_at=?
			WHERE run_id=? AND session_id=? AND status='pending'`, now, runID, sessionID); err != nil {
			return err
		}
		if err := s.completeRuntimeChatTurn(ctx, tx, runID, "canceled", "", now); err != nil {
			return err
		}
		if err := executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, `UPDATE task_runs
			SET status='canceled',claimed_by=NULL,lease_until=NULL,next_check_at=NULL,deadline=NULL,
				revision=revision+1,updated_at=? WHERE run_id=? AND revision=?`, now, runID, revision); err != nil {
			return err
		}
		return insertRuntimeEvent(ctx, tx, "", runID, "run.updated", revision+1, now)
	})
}

func migrateRuntimeEvidence(ctx context.Context, tx *sql.Tx, d dialect) error {
	_, err := tx.ExecContext(ctx, d.addColumn("task_runs", column{name: "evidence_refs", kind: colLong, nullable: true}))
	if err != nil && !d.isDuplicateColumnErr(err) {
		return err
	}
	return nil
}

func (s *dbStore) GetRunSnapshot(ctx context.Context, id string) (*RunClaim, error) {
	var claim RunClaim
	var worker sql.NullString
	var lease sql.NullTime
	err := s.db.QueryRowContext(ctx, "SELECT run_id,COALESCE(task_id,''),COALESCE(session_id,''),COALESCE(turn_id,''),status,input,model_id,skills,claim_generation,revision,claimed_by,lease_until,COALESCE(goal_id,''),goal_version,COALESCE(step_id,''),budget_used FROM task_runs WHERE run_id=?", id).Scan(&claim.RunID, &claim.TaskID, &claim.SessionID, &claim.TurnID, &claim.Status, &claim.Input, &claim.ModelID, &claim.Skills, &claim.Fence.Generation, &claim.Revision, &worker, &lease, &claim.GoalID, &claim.GoalVersion, &claim.StepID, &claim.BudgetUsed)
	if err != nil {
		return nil, mapErr(err, "get runtime snapshot")
	}
	claim.Fence.RunID = claim.RunID
	claim.Fence.WorkerID = worker.String
	claim.LeaseUntil = lease.Time
	return &claim, nil
}

var _ RuntimeAPIStore = (*dbStore)(nil)

func (s *dbStore) ClaimRunRequest(ctx context.Context, key ExecutionRequestKey, worker string, lease time.Duration, finishEmpty bool, capability string) (*ControlAPIReceipt, error) {
	if worker == "" || lease < 10*time.Second || lease > 120*time.Second ||
		(capability != "agent.v1" && capability != "agent.general.v1" && capability != "agent.chat.v1" && capability != "agent.chat.skills.v1") {
		return nil, ErrRunClaimConflict
	}
	if _, err := s.WakeDueRuns(ctx, executionNow(), 20); err != nil {
		return nil, err
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		claim, err := s.claimRunTx(ctx, tx, worker, lease, capability)
		if err != nil {
			return nil, s.mapRunConflict(err)
		}
		if claim == nil {
			if !finishEmpty {
				return nil, errEmptyExecutionPoll
			}
			return &ControlAPIReceipt{StatusCode: 204}, nil
		}
		return &ControlAPIReceipt{StatusCode: 200, Run: claim}, nil
	})
}
func (s *dbStore) RenewRunRequest(ctx context.Context, key ExecutionRequestKey, fence RunFence, lease time.Duration) (*ControlAPIReceipt, error) {
	if lease < 10*time.Second || lease > 120*time.Second {
		return nil, ErrRunClaimConflict
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		_, _, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return nil, err
		}
		until := now.Add(lease)
		if err := executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, "UPDATE task_runs SET lease_until=?,revision=revision+1,updated_at=? WHERE run_id=? AND revision=?", until, now, fence.RunID, revision); err != nil {
			return nil, err
		}
		return &ControlAPIReceipt{StatusCode: 200, LeaseUntil: until, Revision: revision + 1}, nil
	})
}
func (s *dbStore) ReadRunCheckpoint(ctx context.Context, fence RunFence) (*ControlAPIReceipt, error) {
	var receipt *ControlAPIReceipt
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		_, status, revision, _, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return err
		}
		result := &ControlAPIReceipt{StatusCode: 200, Status: status, Revision: revision, Checkpoint: "{}"}
		err = tx.QueryRowContext(ctx, "SELECT `cursor`,checkpoint FROM run_checkpoints WHERE run_id=? ORDER BY `cursor` DESC LIMIT 1", fence.RunID).Scan(&result.Cursor, &result.Checkpoint)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		receipt = result
		return nil
	})
	return receipt, err
}
func (s *dbStore) WriteRunCheckpointRequest(ctx context.Context, key ExecutionRequestKey, fence RunFence, expected int64, checkpoint string) (*ControlAPIReceipt, error) {
	return s.WriteRunCheckpointOptions(ctx, key, fence, RunCheckpointInput{ExpectedCursor: expected, Checkpoint: checkpoint})
}
func (s *dbStore) WriteRunWaitingCheckpointRequest(ctx context.Context, key ExecutionRequestKey, fence RunFence, expected int64, checkpoint string) (*ControlAPIReceipt, error) {
	return s.WriteRunCheckpointOptions(ctx, key, fence, RunCheckpointInput{ExpectedCursor: expected, Checkpoint: checkpoint, WaitReason: "approval"})
}
func (s *dbStore) CompleteRunRequest(ctx context.Context, key ExecutionRequestKey, fence RunFence, expected int64, status, summary string, evidenceRefs []string) (*ControlAPIReceipt, error) {
	if status != "succeeded" && status != "failed" && status != "canceled" {
		return nil, ErrRunClaimConflict
	}
	if evidenceRefs == nil {
		evidenceRefs = []string{}
	}
	refs, err := json.Marshal(evidenceRefs)
	if err != nil {
		return nil, err
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		taskID, _, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return nil, err
		}
		var cursor int64
		var goalID string
		if err := tx.QueryRowContext(ctx, "SELECT checkpoint_cursor,COALESCE(goal_id,'') FROM task_runs WHERE run_id=?", fence.RunID).Scan(&cursor, &goalID); err != nil {
			return nil, err
		}
		if cursor != expected {
			return nil, ErrRunClaimConflict
		}
		if err := s.completeRuntimeChatTurn(ctx, tx, fence.RunID, status, summary, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_runs SET status=?,summary=?,evidence_refs=?,next_check_at=NULL,deadline=NULL,revision=revision+1,updated_at=?,claimed_by=NULL,lease_until=NULL WHERE run_id=?", status, summary, string(refs), now, fence.RunID); err != nil {
			return nil, err
		}
		if taskID != "" {
			if err := clearActiveRun(ctx, tx, taskID, fence.RunID, now); err != nil {
				return nil, err
			}
		}
		if err := clearGoalActiveRun(ctx, tx, goalID, fence.RunID, now); err != nil {
			return nil, err
		}
		if err := insertRuntimeEvent(ctx, tx, taskID, fence.RunID, "run.updated", revision+1, now); err != nil {
			return nil, err
		}
		return &ControlAPIReceipt{StatusCode: 200, Status: status, Revision: revision + 1, Cursor: cursor}, nil
	})
}
func insertRuntimeEvent(ctx context.Context, tx *sql.Tx, taskID, runID, eventType string, revision int64, now time.Time) error {
	payload, err := json.Marshal(map[string]any{"runId": runID, "taskId": taskID, "revision": revision})
	if err != nil {
		return err
	}
	return insertOutboxEvent(ctx, tx, OutboxEvent{EventID: rand.Text(), AggregateType: "run", AggregateID: runID, Revision: revision, Type: eventType, Payload: string(payload), CreatedAt: now, NextAttemptAt: now})
}
