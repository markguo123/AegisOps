package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	// Message is an in-process carrier. The HTTP adapter sends chatMessage,
	// mutually exclusive with the legacy chatText field.
	Message   *RuntimeChatMessage `json:"-"`
	NoMessage bool                `json:"-"`
	Activity  sse.Activity        `json:"activity,omitempty"`
	Tool      *sse.ToolCall       `json:"tool,omitempty"`
	MessageID string              `json:"messageId"`
	PartID    string              `json:"partId"`
	LastIndex int                 `json:"lastIndex"`
	Text      string              `json:"text"`
	Complete  bool                `json:"complete,omitempty"`
}

// RuntimeChatMessage contains only model-authored display fields. Ownership,
// turn, invocation, order and revision are assigned by the API transaction.
type RuntimeChatMessage struct {
	Version   int                `json:"version"`
	MessageID string             `json:"messageId"`
	Purpose   sse.MessagePurpose `json:"purpose"`
	Status    sse.MessageStatus  `json:"status"`
	Parts     []sse.Part         `json:"parts"`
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
	if in.Activity != "" || in.Tool != nil {
		return s.runtimeProgress(ctx, tx, sessionID, turnID, runID, head, in, now)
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
			(!in.Complete && old.Parts[0].LastIndex > in.LastIndex) {
			return ErrRunClaimConflict
		}
		message.ItemOrder = old.ItemOrder
		if in.Complete && message.Parts[0].LastIndex < old.Parts[0].LastIndex {
			message.Parts[0].LastIndex = old.Parts[0].LastIndex
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(item_order),0)+1 FROM chat_items WHERE session_id=?`, sessionID).Scan(&message.ItemOrder); err != nil {
			return err
		}
	} else {
		return err
	}
	event := sse.NewEvent(sessionID, turnID, sse.EventMessageStarted, sse.MessageStartedData{Message: message})
	if in.Complete {
		if err := ensureRuntimeFinalUnique(ctx, tx, sessionID, turnID); err != nil {
			return err
		}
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
	commit := ChatCommit{SessionID: sessionID}
	events := []sse.Event{e}
	items, err := readSnapshotItems(ctx, tx, sessionID, []string{turnID})
	if err != nil {
		return err
	}
	for _, item := range items {
		if tool := item.Tool; tool != nil && (tool.Status == sse.ToolRunning || tool.Status == sse.ToolStarted) {
			tool.Status = sse.ToolUnknown
			tool.Error = "本轮已结束，未取得该调用的最终回执"
			tool.FinishedAt = &now
			commit.Tools = append(commit.Tools, tool)
			events = append(events, sse.NewEvent(sessionID, turnID, sse.EventToolUpdated, sse.ToolUpdatedData{Tool: tool}))
		}
		if m := item.Message; m != nil && m.Status == sse.MessageStreaming {
			m.Status = sse.MessageInterrupted
			m.Error = "本轮已结束，部分输出未完成"
			commit.Messages = append(commit.Messages, m)
			events = append(events, sse.NewEvent(sessionID, turnID, sse.EventMessageFailed, sse.MessageFailedData{Message: m, Code: "PROCESS_INTERRUPTED"}))
		}
	}
	_, revisions, err := appendChatEvents(ctx, tx, sessionID, head, events, now)
	if err != nil {
		return err
	}
	if err := upsertChatObjects(ctx, tx, s.dialect, commit, revisions, head, now); err != nil {
		return err
	}
	return advanceChatHead(ctx, tx, sessionID, head+uint64(len(events)), now)
}

func (s *dbStore) runtimeProgress(ctx context.Context, tx *sql.Tx, sid, tid, run string, head uint64, in RuntimeChatText, now time.Time) error {
	switch in.Activity {
	case sse.ActivityChecking, sse.ActivityGenerating, sse.ActivityExecuting, sse.ActivityVerifying:
	default:
		return ErrRunClaimConflict
	}
	if in.Complete || in.Text != "" {
		return ErrRunClaimConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE turns SET status='running',updated_at=? WHERE id=? AND session_id=? AND status IN ('pending','running','waiting')", now, tid, sid); err != nil {
		return err
	}
	var input string
	if err := tx.QueryRowContext(ctx, "SELECT input FROM turns WHERE id=? AND session_id=?", tid, sid).Scan(&input); err != nil {
		return err
	}
	events := []sse.Event{sse.NewEvent(sid, tid, sse.EventTurnStatus, sse.TurnStatusData{SessionID: sid, TurnID: tid, Input: runtimeChatTextRedactor.Redact(input), Status: sse.TurnRunning, Activity: in.Activity})}
	commit := ChatCommit{SessionID: sid}
	if t := in.Tool; t != nil {
		if t.ToolCallID == "" || t.Name == "" {
			return ErrRunClaimConflict
		}
		switch t.Status {
		case sse.ToolRunning, sse.ToolDenied, sse.ToolUnknown, sse.ToolFailed, sse.ToolSucceeded:
		default:
			return ErrRunClaimConflict
		}
		clean := runtimeChatTextRedactor.Redact
		id := fmt.Sprintf("rt-%x", sha256.Sum256([]byte(run+"\x00"+t.ToolCallID)))
		tool := &sse.ToolCall{ToolCallID: id, TurnID: tid, Name: clean(t.Name), StartedAt: &now}
		var raw []byte
		err := tx.QueryRowContext(ctx, "SELECT payload FROM chat_items WHERE session_id=? AND item_id=? AND turn_id=? AND item_type=?", sid, id, tid, string(sse.ItemTool)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(item_order),0)+1 FROM chat_items WHERE session_id=?", sid).Scan(&tool.ItemOrder); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if json.Unmarshal(raw, tool) != nil || tool.Name != clean(t.Name) {
			return ErrRunClaimConflict
		}
		if t.Params != "" {
			tool.Params = RedactJSONPayload(t.Params)
		}
		if t.Risk != "" {
			tool.Risk = clean(t.Risk)
		}
		tool.Status = t.Status
		if t.Status != sse.ToolRunning {
			ok := t.Status == sse.ToolSucceeded
			tool.Ok = &ok
			tool.FinishedAt = &now
			tool.Result = clean(t.Result)
			tool.Summary = clean(t.Summary)
			tool.Command = clean(t.Command)
			tool.ResultClass = clean(t.ResultClass)
			tool.ErrorCode = clean(t.ErrorCode)
			tool.ExitCode = t.ExitCode
			if tool.StartedAt != nil {
				tool.DurationMs = now.Sub(*tool.StartedAt).Milliseconds()
			}
		}
		events = append(events, sse.NewEvent(sid, tid, sse.EventToolUpdated, sse.ToolUpdatedData{Tool: tool}))
		commit.Tools = []*sse.ToolCall{tool}
	}
	_, rev, err := appendChatEvents(ctx, tx, sid, head, events, now)
	if err != nil {
		return err
	}
	if err := upsertChatObjects(ctx, tx, s.dialect, commit, rev, head, now); err != nil {
		return err
	}
	next := head + uint64(len(events))
	if err := advanceChatHead(ctx, tx, sid, next, now); err != nil {
		return err
	}
	return pruneChatEvents(ctx, tx, sid, next, now)
}
