package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

var ErrTaskEventConflict = errors.New("store: task event conflict")

type TaskEvent struct {
	TaskID, EventID, Type, Payload string
	Seq                            int64
	CreatedAt                      time.Time
}

type TaskEventStore interface {
	AppendTaskEvent(context.Context, string, string, string, string) (*TaskEvent, error)
	ListTaskEvents(context.Context, string, int64, int) ([]TaskEvent, error)
	PurgeTaskEvents(context.Context, time.Time, int) (int64, error)
}

var _ TaskEventStore = (*dbStore)(nil)

const taskEventSelect = "SELECT task_id,seq,event_id,`type`,payload,created_at FROM task_events"

func scanTaskEvent(row scanner) (TaskEvent, error) {
	var event TaskEvent
	err := row.Scan(&event.TaskID, &event.Seq, &event.EventID, &event.Type, &event.Payload, &event.CreatedAt)
	return event, err
}

func (s *dbStore) lockEventTask(ctx context.Context, tx *sql.Tx, taskID string) (int64, error) {
	query := "SELECT revision FROM tasks WHERE task_id=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var revision int64
	err := tx.QueryRowContext(ctx, query, taskID).Scan(&revision)
	return revision, mapErr(err, "lock event task")
}

func (s *dbStore) AppendTaskEvent(ctx context.Context, taskID, eventID, eventType, payload string) (*TaskEvent, error) {
	if taskID == "" || eventID == "" || eventType == "" || !json.Valid([]byte(payload)) {
		return nil, fmt.Errorf("invalid task event")
	}
	event := TaskEvent{TaskID: taskID, EventID: eventID, Type: eventType, Payload: payload}
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.lockEventTask(ctx, tx, taskID); err != nil {
			return err
		}
		event.CreatedAt = executionNow()
		return insertTaskEvent(ctx, tx, &event)
	})
	if errors.Is(err, ErrExists) {
		existing, readErr := scanTaskEvent(s.db.QueryRowContext(ctx, taskEventSelect+" WHERE event_id=?", eventID))
		if readErr != nil {
			return nil, mapErr(readErr, "read duplicate task event")
		}
		if existing.TaskID != taskID || existing.Type != eventType || existing.Payload != payload {
			return nil, ErrTaskEventConflict
		}
		return &existing, nil
	}
	if err != nil {
		return nil, err
	}
	return &event, nil
}

// The caller must lock the task before any MySQL snapshot reads in the transaction.
func insertTaskEvent(ctx context.Context, tx *sql.Tx, event *TaskEvent) error {
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0)+1 FROM task_events WHERE task_id=?", event.TaskID).Scan(&event.Seq); err != nil {
		return mapErr(err, "allocate task event sequence")
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO task_events (task_id,seq,event_id,`type`,payload,created_at) VALUES (?,?,?,?,?,?)",
		event.TaskID, event.Seq, event.EventID, event.Type, event.Payload, event.CreatedAt)
	return mapErr(err, "append task event")
}

func (s *dbStore) ListTaskEvents(ctx context.Context, taskID string, afterSeq int64, limit int) ([]TaskEvent, error) {
	return listV21(ctx, s.db, scanTaskEvent, taskEventSelect+" WHERE task_id=? AND seq>? ORDER BY seq LIMIT ?", taskID, afterSeq, max(0, limit))
}

func appendBusinessEvent(ctx context.Context, tx *sql.Tx, taskID, aggregateType, aggregateID, eventType string, revision int64, data map[string]any, now time.Time) error {
	data["revision"] = revision
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	event := TaskEvent{TaskID: taskID, EventID: uuid.NewString(), Type: eventType, Payload: string(payload), CreatedAt: now}
	if err := insertTaskEvent(ctx, tx, &event); err != nil {
		return err
	}
	return insertOutboxEvent(ctx, tx, OutboxEvent{
		EventID: event.EventID, Type: event.Type, Payload: event.Payload,
		AggregateType: aggregateType, AggregateID: aggregateID, Revision: revision,
		CreatedAt: now, NextAttemptAt: now,
	})
}

type v21Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func listV21[T any](ctx context.Context, db v21Queryer, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
