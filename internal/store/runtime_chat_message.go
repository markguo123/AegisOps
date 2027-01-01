package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func (s *dbStore) checkpointChatMessage(ctx context.Context, tx *sql.Tx, run, session string, in RuntimeChatMessage, now time.Time) error {
	if in.Version != 1 || session == "" || !runtimeMessageToken(in.MessageID) || len(in.Parts) == 0 || len(in.Parts) > 2 {
		return ErrRunClaimConflict
	}
	switch in.Status {
	case sse.MessageStreaming:
		if in.Purpose != sse.PurposePending {
			return ErrRunClaimConflict
		}
	case sse.MessageCompleted:
		if in.Purpose != sse.PurposeCommentary && in.Purpose != sse.PurposeFinal {
			return ErrRunClaimConflict
		}
	case sse.MessageInterrupted, sse.MessageFailed:
		if in.Purpose != sse.PurposePending && in.Purpose != sse.PurposeCommentary {
			return ErrRunClaimConflict
		}
	default:
		return ErrRunClaimConflict
	}
	m := &sse.Message{MessageID: in.MessageID, InvocationID: run, Role: "assistant", Purpose: in.Purpose, Status: in.Status, Parts: append([]sse.Part(nil), in.Parts...)}
	ids, types, total := map[string]bool{}, map[sse.PartType]bool{}, 0
	var answer strings.Builder
	for i := range m.Parts {
		p := &m.Parts[i]
		if !runtimeMessageToken(p.PartID) || ids[p.PartID] || types[p.Type] || p.LastIndex < 0 || (p.Type != sse.PartText && p.Type != sse.PartReasoning) {
			return ErrRunClaimConflict
		}
		ids[p.PartID], types[p.Type] = true, true
		total += len(p.Text)
		p.Text = runtimeChatTextRedactor.Redact(p.Text)
		if p.Type == sse.PartText {
			answer.WriteString(p.Text)
		}
	}
	if total > 256<<10 || in.Purpose == sse.PurposeFinal && strings.TrimSpace(answer.String()) == "" {
		return ErrRunClaimConflict
	}
	err := tx.QueryRowContext(ctx, `SELECT t.id FROM task_runs r JOIN turns t ON t.id=r.turn_id AND t.session_id=r.session_id
		WHERE r.run_id=? AND r.task_id IS NULL AND r.session_id=? AND t.status IN ('pending','running','waiting')`, run, session).Scan(&m.TurnID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRunClaimConflict
	}
	if err != nil {
		return err
	}
	head, _, err := lockChatHead(ctx, tx, s.dialect, session)
	if err != nil {
		return err
	}
	var raw []byte
	var kind string
	err = tx.QueryRowContext(ctx, `SELECT item_type,payload FROM chat_items WHERE session_id=? AND item_id=?`, session, m.MessageID).Scan(&kind, &raw)
	if err == nil {
		var old sse.Message
		if kind != string(sse.ItemMessage) || json.Unmarshal(raw, &old) != nil || old.InvocationID != run || old.TurnID != m.TurnID || old.Status != sse.MessageStreaming {
			return ErrRunClaimConflict
		}
		m.ItemOrder = old.ItemOrder
		for _, p := range old.Parts {
			found := false
			for _, next := range m.Parts {
				if next.PartID == p.PartID {
					if next.Type != p.Type || next.LastIndex < p.LastIndex || in.Status == sse.MessageStreaming && !strings.HasPrefix(next.Text, p.Text) {
						return ErrRunClaimConflict
					}
					found = true
				}
			}
			if !found {
				return ErrRunClaimConflict
			}
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(item_order),0)+1 FROM chat_items WHERE session_id=?`, session).Scan(&m.ItemOrder); err != nil {
			return err
		}
	} else {
		return err
	}
	if in.Purpose == sse.PurposeFinal {
		if err := ensureRuntimeFinalUnique(ctx, tx, session, m.TurnID); err != nil {
			return err
		}
	}
	event := sse.NewEvent(session, m.TurnID, sse.EventMessageStarted, sse.MessageStartedData{Message: m})
	if m.Status == sse.MessageCompleted {
		event = sse.NewEvent(session, m.TurnID, sse.EventMessageCompleted, sse.MessageCompletedData{Message: m})
	}
	if m.Status == sse.MessageInterrupted || m.Status == sse.MessageFailed {
		event = sse.NewEvent(session, m.TurnID, sse.EventMessageFailed, sse.MessageFailedData{Message: m, Code: "PROCESS_INTERRUPTED"})
	}
	committed, revisions, err := appendChatEvents(ctx, tx, session, head, []sse.Event{event}, now)
	if err != nil {
		return err
	}
	if err := upsertChatObjects(ctx, tx, s.dialect, ChatCommit{SessionID: session, Messages: []*sse.Message{m}}, revisions, head, now); err != nil {
		return err
	}
	if in.Purpose == sse.PurposeFinal {
		if err := s.appendRuntimeHistory(ctx, tx, session, answer.String(), now); err != nil {
			return err
		}
	}
	next := head + uint64(len(committed))
	if err := advanceChatHead(ctx, tx, session, next, now); err != nil {
		return err
	}
	return pruneChatEvents(ctx, tx, session, next, now)
}

func ensureRuntimeFinalUnique(ctx context.Context, tx *sql.Tx, session, turn string) error {
	items, err := readSnapshotItems(ctx, tx, session, []string{turn})
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Message != nil && item.Message.Purpose == sse.PurposeFinal {
			return ErrRunClaimConflict
		}
	}
	return nil
}

func runtimeMessageToken(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
