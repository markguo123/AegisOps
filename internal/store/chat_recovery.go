package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/sse"
)

// RecoverChatRuns is called once by the single Backend before accepting runs.
// The former process's workers and approval channels cannot be resumed.
const legacyChatRecovery = " AND NOT EXISTS (SELECT 1 FROM task_runs r WHERE r.task_id IS NULL AND r.turn_id=turns.id AND r.session_id=turns.session_id AND r.status IN ('pending','claimed','running','waiting'))"

func (s *dbStore) RecoverChatRuns(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT session_id FROM turns WHERE status IN ('pending','running','waiting')`+legacyChatRecovery)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.interruptChatRun(ctx, id, true); err != nil {
			return err
		}
	}
	return nil
}

// InterruptChatRun requires that the owner has stopped the session's worker.
func (s *dbStore) InterruptChatRun(ctx context.Context, id string) error {
	return s.interruptChatRun(ctx, id, false)
}

func (s *dbStore) interruptChatRun(ctx context.Context, id string, legacyOnly bool) error {
	filter := ""
	if legacyOnly {
		filter = legacyChatRecovery
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		head, _, err := lockChatHead(ctx, tx, s.dialect, id)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, input FROM turns WHERE session_id = ? AND status IN ('pending','running','waiting')`+filter+` ORDER BY created_at, id`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		c := ChatCommit{SessionID: id}
		var active []string
		now := time.Now().UTC()
		const reason = "PROCESS_INTERRUPTED: 运行已中断，请重新发起诊断"
		for rows.Next() {
			var turnID, input string
			if err := rows.Scan(&turnID, &input); err != nil {
				return err
			}
			active = append(active, turnID)
			c.Events = append(c.Events, sse.NewEvent(id, turnID, sse.EventTurnStatus, sse.TurnStatusData{
				TurnID: turnID, SessionID: id, Input: input, Status: sse.TurnFailed, Error: reason, FinishedAt: &now,
			}))
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(active) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET status = 'failed', error = ?, finished_at = ?, updated_at = ?
			WHERE session_id = ? AND status IN ('pending','running','waiting')`+filter, reason, now, now, id); err != nil {
			return err
		}
		items, err := readSnapshotItems(ctx, tx, id, active)
		if err != nil {
			return err
		}
		for _, item := range items {
			if in := item.Interaction; in != nil && in.Status == sse.InteractionPending {
				in.Status = sse.InteractionInvalidated
				c.Interactions = append(c.Interactions, in)
				c.Events = append(c.Events, sse.NewEvent(id, in.TurnID, sse.EventInteractionUpdated, sse.InteractionUpdatedData{Interaction: in}))
			}
			if m := item.Message; m != nil && m.Status == sse.MessageStreaming {
				m.Status, m.Error = sse.MessageInterrupted, "运行已中断"
				c.Messages = append(c.Messages, m)
				c.Collapse = append(c.Collapse, m.MessageID)
				c.Events = append(c.Events, sse.NewEvent(id, m.TurnID, sse.EventMessageFailed, sse.MessageFailedData{Message: m, Code: "PROCESS_INTERRUPTED"}))
			}
			if tool := item.Tool; tool != nil && (tool.Status == sse.ToolRunning || tool.Status == sse.ToolStarted) {
				tool.Status = sse.ToolUnknown
				var approved int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE session_id = ?
					AND tool_call_id = ? AND run_id IS NULL AND status = 'inline_approved'`, id, tool.ToolCallID).Scan(&approved); err != nil {
					return err
				}
				if approved != 0 {
					tool.Status, tool.Error = sse.ToolFailed, "运行已中断，命令未派发"
					tool.ErrorCode = "NOT_DISPATCHED"
				}
				c.Tools = append(c.Tools, tool)
				c.Events = append(c.Events, sse.NewEvent(id, tool.TurnID, sse.EventToolUpdated, sse.ToolUpdatedData{Tool: tool}))
			}
		}
		events, revisions, err := appendChatEvents(ctx, tx, id, head, c.Events, now)
		if err != nil {
			return err
		}
		if err := upsertChatObjects(ctx, tx, s.dialect, c, revisions, head, now); err != nil {
			return err
		}
		if err := updateInlineExecutions(ctx, tx, c, now); err != nil {
			return err
		}
		for _, messageID := range c.Collapse {
			if _, err := tx.ExecContext(ctx, `DELETE FROM chat_chunks WHERE session_id = ? AND message_id = ?`, id, messageID); err != nil {
				return err
			}
		}
		return advanceChatHead(ctx, tx, id, head+uint64(len(events)), now)
	})
}
