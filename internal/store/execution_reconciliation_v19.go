package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"
)

type ReconciliationConclusion string

const (
	ConfirmedSuccess ReconciliationConclusion = "confirmed_success"
	ConfirmedFailure ReconciliationConclusion = "confirmed_failure"
	PartialEffects   ReconciliationConclusion = "partial_effects"
	CannotDetermine  ReconciliationConclusion = "cannot_determine"
)

type ExecutionObservation struct {
	ObservedAt time.Time `json:"observedAt"`
	Source     string    `json:"source"`
}

func (s *dbStore) SubmitExecutionReconciliation(ctx context.Context, fence ExecutionFence, dispatchID string, observations []ExecutionObservation, evidenceRefs []string, conclusion ReconciliationConclusion) error {
	status := "needs_review"
	switch conclusion {
	case ConfirmedSuccess:
		status = "succeeded"
	case ConfirmedFailure, PartialEffects:
		status = "failed"
	case CannotDetermine:
	default:
		return ErrExecutionResultConflict
	}
	if dispatchID == "" || len(observations) == 0 {
		return ErrExecutionResultConflict
	}
	for _, observation := range observations {
		if observation.Source == "" || observation.ObservedAt.IsZero() {
			return ErrExecutionResultConflict
		}
	}
	summary, err := json.Marshal(map[string]any{"dispatchId": dispatchID, "observations": observations, "conclusion": conclusion})
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(append([]string{}, evidenceRefs...))
	if err != nil {
		return err
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		current, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		now := executionNow()
		if current != "needs_review" || !until.Valid || !until.Time.After(now) {
			return ErrExecutionClaimConflict
		}
		var dispatch string
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(executions.dispatch_id,'') FROM executions JOIN execution_permits ON executions.execution_id=execution_permits.execution_id AND executions.dispatch_id=execution_permits.dispatch_id WHERE executions.execution_id=? AND execution_permits.consumed_at IS NOT NULL AND execution_permits.claim_generation<?`, fence.ExecutionID, fence.Generation).Scan(&dispatch)
		if err == sql.ErrNoRows {
			return ErrExecutionClaimConflict
		}
		if err != nil {
			return err
		}
		if dispatch != dispatchID {
			return ErrExecutionResultConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO execution_results(execution_id,result_id,status,summary,evidence_refs,submitted_by,created_at) VALUES (?,?,?,?,?,?,?)`, fence.ExecutionID, "reconciliation-"+strconv.FormatInt(fence.Generation, 10), status, string(summary), string(evidence), fence.WorkerID, now)
		if err != nil {
			return mapErr(err, "submit execution reconciliation")
		}
		var finished any
		if status != "needs_review" {
			finished = now
		}
		return executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `UPDATE executions SET status=?,result_summary=?,evidence_refs=?,finished_at=?,updated_at=?,revision=revision+1 WHERE execution_id=?`, status, string(summary), string(evidence), finished, now, fence.ExecutionID)
	})
}
