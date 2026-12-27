package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/k8s-ai/k8s-ai/internal/sse"
)

// BeginChatInlineDispatch fences the existing Agent against a second dispatch
// of a frozen chat spec. It never issues a Worker start permit.
func (s *dbStore) BeginChatInlineDispatch(ctx context.Context, sessionID, toolCallID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := `SELECT execution_id, status FROM executions
			WHERE session_id = ? AND tool_call_id = ? AND run_id IS NULL`
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var id, status string
		if err := tx.QueryRowContext(ctx, query, sessionID, toolCallID).Scan(&id, &status); err != nil {
			if err == sql.ErrNoRows {
				return nil // No frozen spec, such as a CLI-only session.
			}
			return err
		}
		if status != "inline_approved" {
			return ErrExecutionClaimConflict
		}
		now := executionNow()
		dispatchID := "inline-" + id
		if err := executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `
			UPDATE executions SET status = 'inline_dispatching', dispatch_id = ?, started_at = ?,
				revision = revision + 1, updated_at = ?
			WHERE execution_id = ? AND status = 'inline_approved'
		`, dispatchID, now, now, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO execution_events
			(execution_id, idx, event_id, type, data, created_at)
			VALUES (?, 0, ?, 'chat.inline.dispatch', '{}', ?)`, id, dispatchID, now)
		return err
	})
}

func updateFrozenChatExecution(ctx context.Context, tx *sql.Tx, sessionID string, tool *sse.ToolCall, resultStatus string) error {
	var id, previous string
	err := tx.QueryRowContext(ctx, `SELECT execution_id, status FROM executions
		WHERE session_id = ? AND tool_call_id = ? AND run_id IS NULL
		  AND status IN ('inline_approved','inline_dispatching')`, sessionID, tool.ToolCallID).Scan(&id, &previous)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	disposition := "confirmed_return"
	if previous == "inline_approved" {
		disposition, resultStatus = "not_dispatched", "failed"
	} else if resultStatus == "needs_review" {
		disposition = "effects_unknown"
	}
	summary, err := json.Marshal(map[string]string{"submissionStatus": disposition, "errorCode": tool.ErrorCode})
	if err != nil {
		return err
	}
	now := executionNow()
	var finished any = now
	if resultStatus == "needs_review" {
		finished = nil
	}
	if err := executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `
		UPDATE executions SET status = ?, result_summary = ?, evidence_refs = '[]', finished_at = ?, lease_until = ?,
			revision = revision + 1, updated_at = ?
		WHERE execution_id = ? AND status = ?`, resultStatus, string(summary), finished, now, now, id, previous); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO execution_results
		(execution_id, result_id, status, summary, evidence_refs, submitted_by, created_at)
		VALUES (?, 'inline-result', ?, ?, '[]', 'chat-inline', ?)`, id, resultStatus, string(summary), now)
	return err
}
