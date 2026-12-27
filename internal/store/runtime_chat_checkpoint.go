package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

var runtimeChatTextRedactor = security.NewRedactor()

// RuntimeChatText is a cumulative safe text checkpoint, using the same part
// indexes as transient deltas. It is committed with the run checkpoint.
type RuntimeChatText struct {
	MessageID string `json:"messageId"`
	PartID    string `json:"partId"`
	LastIndex int    `json:"lastIndex"`
	Text      string `json:"text"`
	Complete  bool   `json:"complete,omitempty"`
}

func (s *dbStore) checkpointChatText(ctx context.Context, tx *sql.Tx, runID, sessionID string, in RuntimeChatText, now time.Time) error {
	if sessionID == "" || in.MessageID == "" || in.PartID == "" || len(in.MessageID) > 128 || len(in.PartID) > 128 ||
		in.LastIndex < 0 || len(in.Text) > 256<<10 || in.Complete && strings.TrimSpace(in.Text) == "" {
		return ErrRunClaimConflict
	}
	var turnID string
	err := tx.QueryRowContext(ctx, `SELECT t.id FROM task_runs r JOIN turns t ON t.id=r.turn_id AND t.session_id=r.session_id
   WHERE r.run_id=? AND r.task_id IS NULL AND r.session_id=? AND t.status IN ('pending','running','waiting')`, runID, sessionID).Scan(&turnID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRunClaimConflict
	}
	if err != nil {
		return err
	}
	head, _, err := lockChatHead(ctx, tx, s.dialect, sessionID)
	if err != nil {
		return err
	}
	message := &sse.Message{MessageID: in.MessageID, TurnID: turnID, InvocationID: runID, Role: "assistant",
		Purpose: sse.PurposePending, Status: sse.MessageStreaming,
		Parts: []sse.Part{{PartID: in.PartID, Type: sse.PartText, Text: runtimeChatTextRedactor.Redact(in.Text), LastIndex: in.LastIndex}},
	}
	var raw []byte
	var kind string
	err = tx.QueryRowContext(ctx, `SELECT item_type,payload FROM chat_items WHERE session_id=? AND item_id=?`, sessionID, in.MessageID).Scan(&kind, &raw)
	if err == nil {
		var old sse.Message
		if kind != string(sse.ItemMessage) || json.Unmarshal(raw, &old) != nil || old.InvocationID != runID || old.TurnID != turnID ||
			old.Status != sse.MessageStreaming || len(old.Parts) != 1 || old.Parts[0].PartID != in.PartID ||
			old.Parts[0].LastIndex > in.LastIndex {
			return ErrRunClaimConflict
		}
		message.ItemOrder = old.ItemOrder
	} else if errors.Is(err, sql.ErrNoRows) {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(item_order),0)+1 FROM chat_items WHERE session_id=?`, sessionID).Scan(&message.ItemOrder); err != nil {
			return err
		}
	} else {
		return err
	}
	event := sse.NewEvent(sessionID, turnID, sse.EventMessageStarted, sse.MessageStartedData{Message: message})
	if in.Complete {
		message.Status, message.Purpose = sse.MessageCompleted, sse.PurposeFinal
		event = sse.NewEvent(sessionID, turnID, sse.EventMessageCompleted, sse.MessageCompletedData{Message: message})
	}
	committed, revisions, err := appendChatEvents(ctx, tx, sessionID, head, []sse.Event{event}, now)
	if err != nil {
		return err
	}
	if err := upsertChatObjects(ctx, tx, s.dialect, ChatCommit{SessionID: sessionID, Messages: []*sse.Message{message}}, revisions, head, now); err != nil {
		return err
	}
	if in.Complete {
		if err := s.appendRuntimeHistory(ctx, tx, sessionID, message.Parts[0].Text, now); err != nil {
			return err
		}
	}
	next := head + uint64(len(committed))
	if err := advanceChatHead(ctx, tx, sessionID, next, now); err != nil {
		return err
	}
	return pruneChatEvents(ctx, tx, sessionID, next, now)
}

func (s *dbStore) appendRuntimeHistory(ctx context.Context, tx *sql.Tx, sessionID, answer string, now time.Time) error {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT data FROM sessions WHERE id=? AND mode IN ('general','cluster')", sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var sess session.Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return err
	}
	if err := loadChatModelHistory(ctx, tx, &sess); err != nil {
		return err
	}
	sess.AddMessage(session.Message{Role: "assistant", Type: "text", Content: answer, Timestamp: now})
	metadata, err := persistChatModelHistory(ctx, tx, &sess, now)
	if err != nil {
		return err
	}
	_, err = updateSession(ctx, tx, metadata, s.sessionMaxBytes)
	return err
}

func (s *dbStore) completeRuntimeChatTurn(ctx context.Context, tx *sql.Tx, runID, status, summary string, now time.Time) error {
	var sessionID, turnID, input string
	err := tx.QueryRowContext(ctx, `SELECT t.session_id,t.id,t.input FROM task_runs r
		JOIN turns t ON t.id=r.turn_id AND t.session_id=r.session_id
		WHERE r.run_id=? AND r.task_id IS NULL AND t.status IN ('pending','running','waiting')`, runID).Scan(&sessionID, &turnID, &input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	head, _, err := lockChatHead(ctx, tx, s.dialect, sessionID)
	if err != nil {
		return err
	}
	state := sse.TurnDone
	reason := ""
	switch status {
	case "failed":
		state = sse.TurnFailed
		reason = runtimeChatTextRedactor.Redact(summary)
	case "canceled":
		state = sse.TurnCanceled
	}
	if err := executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, `UPDATE turns SET status=?,error=?,finished_at=?,updated_at=?
		WHERE id=? AND session_id=? AND status IN ('pending','running','waiting')`, string(state), reason, now, now, turnID, sessionID); err != nil {
		return err
	}
	e := sse.NewEvent(sessionID, turnID, sse.EventTurnStatus, sse.TurnStatusData{
		TurnID: turnID, SessionID: sessionID, Input: runtimeChatTextRedactor.Redact(input), Status: state, Error: reason, FinishedAt: &now,
	})
	if _, _, err := appendChatEvents(ctx, tx, sessionID, head, []sse.Event{e}, now); err != nil {
		return err
	}
	return advanceChatHead(ctx, tx, sessionID, head+1, now)
}
