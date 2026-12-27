package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

// Nonpositive event positions have no browser cursor. A model checkpoint is
// written in the same transaction as its session metadata and chat command.
const (
	modelHistoryEvent = "model.history.message"
	modelHistoryStart = "model.history.checkpoint"
)

func persistChatModelHistory(ctx context.Context, tx *sql.Tx, sess *session.Session, now time.Time) (*session.Session, error) {
	safe := redactSessionForStore(sess)
	safe.MessageCount, safe.Title = sessionIndexSnapshot(safe)
	var previous int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0)
		FROM chat_events WHERE session_id = ? AND seq < 0`, sess.ID).Scan(&previous); err != nil {
		return nil, err
	}
	checkpoint := previous - 1
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat_events (session_id, seq, event_type, turn_id, payload, created_at)
		VALUES (?, ?, ?, '', 'null', ?)
	`, sess.ID, checkpoint, modelHistoryStart, now); err != nil {
		return nil, err
	}
	for start := 0; start < len(safe.Messages); {
		var values strings.Builder
		var args []any
		var bytes int
		i := start
		for ; i < len(safe.Messages) && i-start < chatInsertBatchRows && bytes < chatInsertBatchBytes; i++ {
			raw, err := json.Marshal(safe.Messages[i])
			if err != nil {
				return nil, fmt.Errorf("encode model history message: %w", err)
			}
			if i != start {
				values.WriteString(", ")
			}
			values.WriteString("(?, ?, ?, '', ?, ?)")
			args = append(args, sess.ID, checkpoint-int64(i)-1, modelHistoryEvent, string(raw), now)
			bytes += len(raw)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chat_events
			(session_id, seq, event_type, turn_id, payload, created_at) VALUES `+values.String(), args...); err != nil {
			return nil, fmt.Errorf("persist model history checkpoint: %w", err)
		}
		start = i
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_events
		WHERE session_id = ? AND seq < 0 AND seq > ? AND event_type IN (?, ?)`,
		sess.ID, checkpoint, modelHistoryStart, modelHistoryEvent); err != nil {
		return nil, err
	}
	safe.Messages = nil
	return safe, nil
}

func loadChatModelHistory(ctx context.Context, q queryer, sess *session.Session) error {
	rows, err := q.QueryContext(ctx, `
		SELECT seq, event_type, payload FROM chat_events WHERE session_id = ? AND seq < 0 AND event_type IN (?, ?)
		ORDER BY seq DESC
	`, sess.ID, modelHistoryStart, modelHistoryEvent)
	if err != nil {
		return err
	}
	defer rows.Close()
	var messages []session.Message
	var checkpoint int64
	for rows.Next() {
		var pos int64
		var eventType string
		var raw []byte
		if err := rows.Scan(&pos, &eventType, &raw); err != nil {
			return err
		}
		if eventType == modelHistoryStart {
			checkpoint = pos
			messages = []session.Message{}
			continue
		}
		if messages == nil || pos != checkpoint-int64(len(messages))-1 {
			return fmt.Errorf("noncontiguous model history for session %s", sess.ID)
		}
		var message session.Message
		if err := json.Unmarshal(raw, &message); err != nil {
			return fmt.Errorf("decode model history message: %w", err)
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if messages != nil {
		sess.Messages = messages
	}
	return nil
}

func updateProjectedSession(ctx context.Context, tx *sql.Tx, d dialect, sess *session.Session, limit int64) (SessionSizeReport, error) {
	query := `SELECT head FROM chat_stream_heads WHERE session_id = ?`
	if d.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var head uint64
	if err := tx.QueryRowContext(ctx, query, sess.ID).Scan(&head); err != nil {
		if err == sql.ErrNoRows {
			return updateSession(ctx, tx, sess, limit)
		}
		return SessionSizeReport{}, err
	}
	var projected int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_events
		WHERE session_id = ? AND seq < 0 AND event_type = ?`, sess.ID, modelHistoryStart).Scan(&projected); err != nil {
		return SessionSizeReport{}, err
	}
	if projected == 0 {
		return updateSession(ctx, tx, sess, limit)
	}
	// An indexed list entry has no history body to replace.
	if sess.Messages == nil && sess.MessageCount > 0 {
		return updateSession(ctx, tx, sess, limit)
	}
	metadata, err := persistChatModelHistory(ctx, tx, sess, time.Now().UTC())
	if err != nil {
		return SessionSizeReport{}, err
	}
	return updateSession(ctx, tx, metadata, limit)
}

// BackfillChatModelHistory folds legacy history into the current checkpoint
// only after legacy display migration has had a chance to read it.
func (s *dbStore) BackfillChatModelHistory(ctx context.Context, sessionID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := lockChatHead(ctx, tx, s.dialect, sessionID); err != nil {
			return err
		}
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM sessions WHERE id = ?`, sessionID).Scan(&raw)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		var sess session.Session
		if err := json.Unmarshal(raw, &sess); err != nil {
			return err
		}
		if len(sess.Messages) == 0 {
			return nil
		}
		now := time.Now().UTC()
		metadata, err := persistChatModelHistory(ctx, tx, &sess, now)
		if err != nil {
			return err
		}
		w, _, err := newSessionWrite(metadata, s.sessionMaxBytes)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET data = ?, data_size = ?, message_count = ?, title = ?
			WHERE id = ?`, w.data, w.size, w.row.MessageCount, w.row.Title, sessionID)
		return err
	})
}
