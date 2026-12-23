package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

type ExecutionResultAPIStore interface {
	SubmitExecutionResultRequest(context.Context, ExecutionRequestKey, ExecutionFence, ExecutionResult) (*ControlAPIReceipt, error)
}

// Result, resulting revision, notification and retry receipt are one commit.
func (s *dbStore) SubmitExecutionResultRequest(ctx context.Context, key ExecutionRequestKey, fence ExecutionFence, input ExecutionResult) (*ControlAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		result, err := s.submitExecutionResultTx(ctx, tx, fence, input)
		if err != nil {
			return nil, err
		}
		identity, _ := json.Marshal([]string{fence.ExecutionID, result.ResultID})
		digest := sha256.Sum256(identity)
		eventID := "execution-result-" + hex.EncodeToString(digest[:])
		var revision int64
		var status string
		if err := tx.QueryRowContext(ctx, "SELECT revision,status FROM executions WHERE execution_id=?", fence.ExecutionID).Scan(&revision, &status); err != nil {
			return nil, err
		}
		// Different transport keys read current execution state; outbox payloads
		// remain hints and never serve as the business or receipt fact source.
		receipt := &ControlAPIReceipt{StatusCode: 200, Status: status, Revision: revision}
		var found int
		err = tx.QueryRowContext(ctx, "SELECT 1 FROM platform_outbox WHERE event_id=?", eventID).Scan(&found)
		if err == nil {
			return receipt, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		payload, err := json.Marshal(map[string]any{"executionId": fence.ExecutionID, "resultId": result.ResultID, "status": status, "revision": revision})
		if err != nil {
			return nil, err
		}
		now := executionNow()
		if err := insertOutboxEvent(ctx, tx, OutboxEvent{EventID: eventID, AggregateType: "execution", AggregateID: fence.ExecutionID, Revision: revision, Type: "execution.result", Payload: string(payload), CreatedAt: now, NextAttemptAt: now}); err != nil {
			return nil, err
		}
		return receipt, nil
	})
}
