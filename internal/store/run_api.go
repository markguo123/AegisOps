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
	ReadExecutionRequest(context.Context, ExecutionRequestKey) (*ControlAPIReceipt, error)
	GetRunSnapshot(context.Context, string) (*RunClaim, error)
	ClaimRunRequest(context.Context, ExecutionRequestKey, string, time.Duration, bool) (*ControlAPIReceipt, error)
	RenewRunRequest(context.Context, ExecutionRequestKey, RunFence, time.Duration) (*ControlAPIReceipt, error)
	ReadRunCheckpoint(context.Context, RunFence) (*ControlAPIReceipt, error)
	WriteRunCheckpointRequest(context.Context, ExecutionRequestKey, RunFence, int64, string) (*ControlAPIReceipt, error)
	CompleteRunRequest(context.Context, ExecutionRequestKey, RunFence, int64, string, string, []string) (*ControlAPIReceipt, error)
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
	err := s.db.QueryRowContext(ctx, "SELECT run_id,COALESCE(task_id,''),COALESCE(session_id,''),COALESCE(turn_id,''),status,input,model_id,skills,claim_generation,revision,claimed_by,lease_until FROM task_runs WHERE run_id=?", id).Scan(&claim.RunID, &claim.TaskID, &claim.SessionID, &claim.TurnID, &claim.Status, &claim.Input, &claim.ModelID, &claim.Skills, &claim.Fence.Generation, &claim.Revision, &worker, &lease)
	if err != nil {
		return nil, mapErr(err, "get runtime snapshot")
	}
	claim.Fence.RunID = claim.RunID
	claim.Fence.WorkerID = worker.String
	claim.LeaseUntil = lease.Time
	return &claim, nil
}

var _ RuntimeAPIStore = (*dbStore)(nil)

func (s *dbStore) ClaimRunRequest(ctx context.Context, key ExecutionRequestKey, worker string, lease time.Duration, finishEmpty bool) (*ControlAPIReceipt, error) {
	if worker == "" || lease < 10*time.Second || lease > 120*time.Second {
		return nil, ErrRunClaimConflict
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		claim, err := s.claimRunTx(ctx, tx, worker, lease)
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
	if expected < 0 || !json.Valid([]byte(checkpoint)) {
		return nil, ErrRunClaimConflict
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		taskID, _, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return nil, err
		}
		var cursor int64
		if err := tx.QueryRowContext(ctx, "SELECT checkpoint_cursor FROM task_runs WHERE run_id=?", fence.RunID).Scan(&cursor); err != nil {
			return nil, err
		}
		if cursor != expected {
			return nil, ErrRunClaimConflict
		}
		cursor++
		if _, err := tx.ExecContext(ctx, "INSERT INTO run_checkpoints (run_id,`cursor`,checkpoint,created_at) VALUES (?,?,?,?)", fence.RunID, cursor, checkpoint, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM run_checkpoints WHERE run_id=? AND `cursor`<?", fence.RunID, max(int64(0), cursor-4)); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_runs SET checkpoint_cursor=?,status='running',revision=revision+1,updated_at=? WHERE run_id=?", cursor, now, fence.RunID); err != nil {
			return nil, err
		}
		if err := insertRuntimeEvent(ctx, tx, taskID, fence.RunID, "run.updated", revision+1, now); err != nil {
			return nil, err
		}
		return &ControlAPIReceipt{StatusCode: 200, Cursor: cursor, Revision: revision + 1, Status: "running"}, nil
	})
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
		if err := tx.QueryRowContext(ctx, "SELECT checkpoint_cursor FROM task_runs WHERE run_id=?", fence.RunID).Scan(&cursor); err != nil {
			return nil, err
		}
		if cursor != expected {
			return nil, ErrRunClaimConflict
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_runs SET status=?,summary=?,evidence_refs=?,revision=revision+1,updated_at=?,claimed_by=NULL,lease_until=NULL WHERE run_id=?", status, summary, string(refs), now, fence.RunID); err != nil {
			return nil, err
		}
		if taskID != "" {
			if err := clearActiveRun(ctx, tx, taskID, fence.RunID, now); err != nil {
				return nil, err
			}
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
