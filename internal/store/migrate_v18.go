package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func migrateV18(ctx context.Context, tx *sql.Tx, d dialect) error {
	_, err := tx.ExecContext(ctx, d.createTable(tableSpec{
		name: "tool_execution_outbox",
		cols: []column{
			{name: "execution_id", kind: colText},
			{name: "session_id", kind: colText},
			{name: "tool_call_id", kind: colText},
			{name: "created_at", kind: colTime},
			{name: "delivered_at", kind: colTimeOrNull},
		},
		primaryKey: []string{"execution_id"},
	}))
	return err
}

// ApprovedExecution carries the normalized action bound to an approved chat tool call.
type ApprovedExecution struct {
	ID, ApprovalID, ToolCallID  string
	UserID, ClusterID, ToolName string
	Arguments                   json.RawMessage
	Inline                      bool
}

func insertApprovedExecution(ctx context.Context, tx *sql.Tx, c ChatCommit, e *ApprovedExecution, now time.Time) error {
	if e == nil || e.ID == "" || e.ApprovalID == "" || e.ToolCallID == "" || e.UserID == "" ||
		e.ClusterID == "" || e.ToolName == "" || !json.Valid(e.Arguments) {
		return fmt.Errorf("commit execution: incomplete approved action")
	}
	bound := false
	for _, approval := range c.Interactions {
		if approval != nil && approval.InteractionID == e.ApprovalID && (approval.ToolCallID == e.ToolCallID || slices.Contains(approval.ToolCallIDs, e.ToolCallID)) &&
			approval.Kind == sse.InteractionApproval && approval.Status == sse.InteractionApproved {
			bound = true
			break
		}
	}
	if !bound {
		return fmt.Errorf("commit execution: missing matching approved interaction")
	}
	status := "approved"
	if e.Inline {
		status = "inline_approved"
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tool_executions (session_id, tool_call_id, execution_id, approval_id,
			user_id, cluster_id, tool_name, arguments, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.SessionID, e.ToolCallID, e.ID, e.ApprovalID, e.UserID, e.ClusterID, e.ToolName, string(e.Arguments), status, now); err != nil {
		return fmt.Errorf("insert approved execution: %w", err)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO tool_execution_outbox (execution_id, session_id, tool_call_id, created_at)
		VALUES (?, ?, ?, ?)`, e.ID, c.SessionID, e.ToolCallID, now)
	if err != nil {
		return fmt.Errorf("insert execution outbox event: %w", err)
	}
	return nil
}

// updateInlineExecutions follows the existing Agent result stream in the same
// transaction as the tool card. Worker-owned records are fenced separately.
func updateInlineExecutions(ctx context.Context, tx *sql.Tx, c ChatCommit, now time.Time) error {
	for _, tool := range c.Tools {
		if tool == nil {
			continue
		}
		var status string
		switch tool.Status {
		case sse.ToolSucceeded:
			status = "succeeded"
		case sse.ToolFailed, sse.ToolDenied:
			status = "failed"
		case sse.ToolUnknown:
			status = "needs_review"
		default:
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tool_executions SET status=?
			WHERE session_id=? AND tool_call_id=? AND status='inline_approved' AND claim_generation=0`,
			status, c.SessionID, tool.ToolCallID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tool_execution_outbox SET delivered_at=?
			WHERE session_id=? AND tool_call_id=? AND delivered_at IS NULL
			AND execution_id IN (SELECT execution_id FROM tool_executions
				WHERE session_id=? AND tool_call_id=? AND claim_generation=0
				AND status IN ('succeeded','failed','needs_review'))`,
			now, c.SessionID, tool.ToolCallID, c.SessionID, tool.ToolCallID); err != nil {
			return err
		}
	}
	return nil
}
