package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type ExecutionView struct {
	Status     string               `json:"status"`
	SpecDigest string               `json:"specDigest"`
	DispatchID string               `json:"dispatchId"`
	Revision   int64                `json:"revision"`
	Result     *ExecutionViewResult `json:"result,omitempty"`
}
type ExecutionViewResult struct {
	ResultID     string          `json:"resultId"`
	Status       string          `json:"status"`
	Summary      json.RawMessage `json:"summary"`
	EvidenceRefs json.RawMessage `json:"evidenceRefs"`
	OutputRef    string          `json:"outputRef,omitempty"`
}
type ExecutionViewStore interface {
	GetExecutionView(context.Context, ExecutionFence) (*ExecutionView, error)
}

// ReadCompletedExecution is used after the API has verified the immutable owner/session binding.
func (s *dbStore) ReadCompletedExecution(ctx context.Context, id string) (*ExecutionView, error) {
	var view ExecutionView
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		if err := readExecutionView(ctx, tx, id, &view); err != nil {
			return err
		}
		if view.Status != "succeeded" && view.Status != "failed" && view.Status != "canceled" && view.Status != "needs_review" {
			return ErrExecutionResultConflict
		}
		return nil
	})
	return &view, err
}

func (s *dbStore) GetExecutionView(ctx context.Context, fence ExecutionFence) (*ExecutionView, error) {
	var view ExecutionView
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		_, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		if !until.Valid || !until.Time.After(executionNow()) {
			return ErrExecutionClaimConflict
		}
		return readExecutionView(ctx, tx, fence.ExecutionID, &view)

	})
	return &view, err
}

func readExecutionView(ctx context.Context, tx *sql.Tx, executionID string, view *ExecutionView) error {
	if err := tx.QueryRowContext(ctx, "SELECT status,spec_digest,COALESCE(dispatch_id,''),revision FROM executions WHERE execution_id=?", executionID).Scan(&view.Status, &view.SpecDigest, &view.DispatchID, &view.Revision); err != nil {
		return err
	}
	var result ExecutionViewResult
	var summary, refs string
	err := tx.QueryRowContext(ctx, "SELECT result_id,status,summary,evidence_refs,COALESCE(output_ref,'') FROM execution_results WHERE execution_id=? ORDER BY created_at DESC,result_id DESC LIMIT 1", executionID).Scan(&result.ResultID, &result.Status, &summary, &refs, &result.OutputRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !json.Valid([]byte(summary)) {
		encoded, _ := json.Marshal(summary)
		summary = string(encoded)
	}
	if !json.Valid([]byte(refs)) {
		return ErrExecutionResultConflict
	}
	result.Summary = json.RawMessage(RedactJSONPayload(summary))
	result.EvidenceRefs = json.RawMessage(refs)
	view.Result = &result
	return nil
}

func (s *dbStore) ReadRunExecution(ctx context.Context, fence RunFence, executionID string) (*ExecutionView, error) {
	var view ExecutionView
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		task, status, _, _, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return err
		}
		if status != "claimed" && status != "running" {
			return ErrRunClaimConflict
		}
		var matched int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM executions e JOIN task_runs r ON r.run_id=e.run_id WHERE e.execution_id=? AND r.run_id=? AND COALESCE(e.task_id,'')=? AND (r.task_id IS NOT NULL OR (r.session_id IS NOT NULL AND e.session_id=r.session_id))`, executionID, fence.RunID, task).Scan(&matched)
		if err != nil {
			return mapErr(err, "read run execution binding")
		}
		return readExecutionView(ctx, tx, executionID, &view)
	})
	if err != nil {
		return nil, err
	}
	return &view, nil
}
