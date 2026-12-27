package store

import (
	"context"
	"crypto/rand"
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
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		return s.submitReconciliationTx(ctx, tx, fence, dispatchID, observations, evidenceRefs, conclusion)
	})
}

func (s *dbStore) submitReconciliationTx(ctx context.Context, tx *sql.Tx, fence ExecutionFence, dispatchID string, observations []ExecutionObservation, evidenceRefs []string, conclusion ReconciliationConclusion) error {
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

	current, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
	if err != nil {
		return err
	}
	now := executionNow()
	if current != "needs_review" || !until.Valid || !until.Time.After(now) {
		return ErrExecutionClaimConflict
	}
	var dispatch string
	err = tx.QueryRowContext(ctx, `SELECT e.dispatch_id FROM executions e
		WHERE e.execution_id = ? AND
			(EXISTS (SELECT 1 FROM execution_permits p WHERE p.execution_id = e.execution_id
				AND p.dispatch_id = e.dispatch_id AND p.consumed_at IS NOT NULL AND p.claim_generation < ?)
			OR (e.run_id IS NULL AND e.origin_type = 'session' AND EXISTS (
				SELECT 1 FROM execution_events v WHERE v.execution_id = e.execution_id
					AND v.event_id = e.dispatch_id AND v.type = 'chat.inline.dispatch' AND v.idx = 0)))`,
		fence.ExecutionID, fence.Generation).Scan(&dispatch)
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
}

type ReconciliationAPIStore interface {
	SubmitReconciliationRequest(context.Context, ExecutionRequestKey, ExecutionFence, string, []ExecutionObservation, []string, ReconciliationConclusion) (*ControlAPIReceipt, error)
}

func (s *dbStore) SubmitReconciliationRequest(ctx context.Context, key ExecutionRequestKey, fence ExecutionFence, dispatch string, observations []ExecutionObservation, evidence []string, conclusion ReconciliationConclusion) (*ControlAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		if err := s.submitReconciliationTx(ctx, tx, fence, dispatch, observations, evidence, conclusion); err != nil {
			return nil, err
		}
		var receipt ControlAPIReceipt
		receipt.StatusCode = 200
		if err := tx.QueryRowContext(ctx, "SELECT status,revision FROM executions WHERE execution_id=?", fence.ExecutionID).Scan(&receipt.Status, &receipt.Revision); err != nil {
			return nil, err
		}
		payload, err := json.Marshal(map[string]any{"executionId": fence.ExecutionID, "dispatchId": dispatch, "status": receipt.Status, "revision": receipt.Revision})
		if err != nil {
			return nil, err
		}
		now := executionNow()
		if err := insertOutboxEvent(ctx, tx, OutboxEvent{EventID: rand.Text(), AggregateType: "execution", AggregateID: fence.ExecutionID, Revision: receipt.Revision, Type: "execution.reconciled", Payload: string(payload), CreatedAt: now, NextAttemptAt: now}); err != nil {
			return nil, err
		}
		return &receipt, nil
	})
}
