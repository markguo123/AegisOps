package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var (
	ErrExecutionResultConflict     = errors.New("store: RESULT_CONFLICT")
	ErrExecutionEventOrderConflict = errors.New("store: EVENT_ORDER_CONFLICT")
)

type ExecutionResult struct {
	ExecutionID, ResultID, Status, Summary, EvidenceRefs, OutputRef, SubmittedBy string
	CreatedAt                                                                    time.Time
}

type ExecutionEvent struct {
	ExecutionID, EventID, Type, Data string
	Index                            int64
	CreatedAt                        time.Time
}

// SubmitExecutionResult accepts normalized, redacted JSON and safe output references.
func (s *dbStore) SubmitExecutionResult(ctx context.Context, fence ExecutionFence, input ExecutionResult) (*ExecutionResult, error) {
	if input.ResultID == "" {
		return nil, ErrExecutionResultConflict
	}
	input.ExecutionID = fence.ExecutionID
	input.SubmittedBy = fence.WorkerID
	var saved *ExecutionResult
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		saved, err = s.submitExecutionResultTx(ctx, tx, fence, input)
		return err
	})
	return saved, err
}

func (s *dbStore) submitExecutionResultTx(ctx context.Context, tx *sql.Tx, fence ExecutionFence, input ExecutionResult) (*ExecutionResult, error) {
	if input.ResultID == "" {
		return nil, ErrExecutionResultConflict
	}
	input.ExecutionID = fence.ExecutionID
	input.SubmittedBy = fence.WorkerID
	var saved ExecutionResult

	status, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
	if err != nil {
		return nil, err
	}
	saved = ExecutionResult{ExecutionID: fence.ExecutionID, ResultID: input.ResultID}
	err = tx.QueryRowContext(ctx, `SELECT status,summary,evidence_refs,COALESCE(output_ref,''),submitted_by,created_at
 FROM execution_results WHERE execution_id=? AND result_id=?`, fence.ExecutionID, input.ResultID).Scan(&saved.Status, &saved.Summary, &saved.EvidenceRefs, &saved.OutputRef, &saved.SubmittedBy, &saved.CreatedAt)
	if err == nil {
		if saved.Status != input.Status || saved.Summary != input.Summary || saved.EvidenceRefs != input.EvidenceRefs || saved.OutputRef != input.OutputRef || saved.SubmittedBy != input.SubmittedBy {
			return nil, ErrExecutionResultConflict
		}
		return &saved, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	now := executionNow()
	if !until.Valid || !until.Time.After(now) || (status != "running" && status != "canceling") {
		return nil, ErrExecutionClaimConflict
	}
	if input.OutputRef != "" {
		artifact, err := s.lockArtifact(ctx, tx, input.OutputRef)
		if err != nil || artifact.ExecutionID != fence.ExecutionID || artifact.Status != "complete" ||
			!artifact.RetentionUntil.After(now) {
			return nil, ErrExecutionResultConflict
		}
	}
	var finishedAt any = now
	switch input.Status {
	case "succeeded", "failed", "canceled":
	case "needs_review":
		finishedAt = nil
	default:
		return nil, ErrExecutionResultConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO execution_results(execution_id,result_id,status,summary,evidence_refs,output_ref,submitted_by,created_at)
 VALUES (?,?,?,?,?,?,?,?)`, fence.ExecutionID, input.ResultID, input.Status, input.Summary, input.EvidenceRefs, optionalExecutionText(input.OutputRef), fence.WorkerID, now)
	if err != nil {
		return nil, mapErr(err, "submit execution result")
	}
	if err := executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `UPDATE executions SET status=?,result_summary=?,evidence_refs=?,
 finished_at=?,updated_at=?,revision=revision+1 WHERE execution_id=?`, input.Status, input.Summary, input.EvidenceRefs, finishedAt, now, fence.ExecutionID); err != nil {
		return nil, err
	}
	saved = input
	saved.CreatedAt = now
	return &saved, nil
}

// AppendExecutionEvent accepts normalized, redacted event data. The first index is zero.
func (s *dbStore) AppendExecutionEvent(ctx context.Context, fence ExecutionFence, input ExecutionEvent) (*ExecutionEvent, error) {
	if input.EventID == "" || input.Type == "" || input.Type == "chat.inline.dispatch" || input.Index < 0 {
		return nil, ErrExecutionEventOrderConflict
	}
	input.ExecutionID = fence.ExecutionID
	var saved ExecutionEvent
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		status, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		saved.EventID = input.EventID
		err = tx.QueryRowContext(ctx, `SELECT execution_id,idx,type,data,created_at FROM execution_events WHERE event_id=?`, input.EventID).Scan(&saved.ExecutionID, &saved.Index, &saved.Type, &saved.Data, &saved.CreatedAt)
		if err == nil {
			if saved.ExecutionID != input.ExecutionID || saved.Index != input.Index || saved.Type != input.Type || saved.Data != input.Data {
				return ErrExecutionEventOrderConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := executionNow()
		if !until.Valid || !until.Time.After(now) || (status != "claimed" && status != "running" && status != "canceling") {
			return ErrExecutionClaimConflict
		}
		var next int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(idx),-1)+1 FROM execution_events WHERE execution_id=?`, fence.ExecutionID).Scan(&next); err != nil {
			return err
		}
		if input.Index != next {
			return ErrExecutionEventOrderConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO execution_events(execution_id,idx,event_id,type,data,created_at) VALUES (?,?,?,?,?,?)`, fence.ExecutionID, input.Index, input.EventID, input.Type, input.Data, now)
		if isUniqueViolation(err) {
			return ErrExecutionEventOrderConflict
		}
		if err != nil {
			return err
		}
		saved = input
		saved.CreatedAt = now
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}
