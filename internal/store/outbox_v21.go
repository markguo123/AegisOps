package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrOutboxConflict = errors.New("store: outbox conflict")

type OutboxEvent struct {
	EventID, AggregateType, AggregateID, Type, Payload string
	Revision                                           int64
	ClaimGeneration                                    int64
	CreatedAt, NextAttemptAt                           time.Time
	Attempts                                           int
	LeaseUntil, DeliveredAt                            sql.NullTime
	ClaimedBy                                          sql.NullString
}

type PlatformOutboxStore interface {
	EnqueueOutboxEvent(context.Context, OutboxEvent) error
	ClaimOutboxEvent(context.Context, string, time.Duration) (*OutboxEvent, error)
	RetryOutboxDelivery(context.Context, string) error
	ConfirmOutboxDelivery(context.Context, string) error
	AckOutboxGroup(context.Context, string, string) error
	ListOutboxGroupAcks(context.Context, string) ([]string, error)
	ListUnackedOutboxEvents(context.Context, string, int) ([]OutboxEvent, error)
	GetOutboxEvent(context.Context, string) (*OutboxEvent, error)
	PurgeOutboxDelivered(context.Context, time.Time, int) (int64, error)
}

var _ PlatformOutboxStore = (*dbStore)(nil)

const outboxSelect = "SELECT event_id,aggregate_type,aggregate_id,revision,`type`,payload,created_at,next_attempt_at,attempts,lease_until,claimed_by,delivered_at,claim_generation FROM platform_outbox"
const outboxClaimable = "delivered_at IS NULL AND next_attempt_at<=? AND (lease_until IS NULL OR lease_until<=?)"

func scanOutboxEvent(row scanner) (OutboxEvent, error) {
	var e OutboxEvent
	err := row.Scan(&e.EventID, &e.AggregateType, &e.AggregateID, &e.Revision, &e.Type, &e.Payload,
		&e.CreatedAt, &e.NextAttemptAt, &e.Attempts, &e.LeaseUntil, &e.ClaimedBy, &e.DeliveredAt, &e.ClaimGeneration)
	return e, err
}

type v21Execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertOutboxEvent(ctx context.Context, db v21Execer, e OutboxEvent) error {
	_, err := db.ExecContext(ctx, "INSERT INTO platform_outbox (event_id,aggregate_type,aggregate_id,revision,`type`,payload,created_at,next_attempt_at) VALUES (?,?,?,?,?,?,?,?)",
		e.EventID, e.AggregateType, e.AggregateID, e.Revision, e.Type, e.Payload, e.CreatedAt, e.NextAttemptAt)
	return mapErr(err, "enqueue outbox event")
}

func (s *dbStore) EnqueueOutboxEvent(ctx context.Context, e OutboxEvent) error {
	if e.EventID == "" || e.AggregateType == "" || e.AggregateID == "" || e.Type == "" || !json.Valid([]byte(e.Payload)) {
		return fmt.Errorf("invalid outbox event")
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = executionNow()
	}
	if e.NextAttemptAt.IsZero() {
		e.NextAttemptAt = e.CreatedAt
	}
	return insertOutboxEvent(ctx, s.db, e)
}

func (s *dbStore) GetOutboxEvent(ctx context.Context, eventID string) (*OutboxEvent, error) {
	e, err := scanOutboxEvent(s.db.QueryRowContext(ctx, outboxSelect+" WHERE event_id=?", eventID))
	if err != nil {
		return nil, mapErr(err, "get outbox event")
	}
	return &e, nil
}

func (s *dbStore) ClaimOutboxEvent(ctx context.Context, workerID string, lease time.Duration) (*OutboxEvent, error) {
	if workerID == "" || lease < time.Millisecond {
		return nil, fmt.Errorf("invalid outbox claim")
	}
	var claimed *OutboxEvent
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		now := executionNow()
		query := outboxSelect + " WHERE " + outboxClaimable + " ORDER BY next_attempt_at,event_id LIMIT 1"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE SKIP LOCKED"
		}
		e, err := scanOutboxEvent(tx.QueryRowContext(ctx, query, now, now))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		until := now.Add(lease).Truncate(time.Millisecond)
		if err := executionAffected(ErrOutboxConflict, tx.ExecContext, ctx,
			"UPDATE platform_outbox SET claimed_by=?,lease_until=?,claim_generation=claim_generation+1 WHERE event_id=? AND "+outboxClaimable,
			workerID, until, e.EventID, now, now); err != nil {
			return err
		}
		e.ClaimedBy = sql.NullString{String: workerID, Valid: true}
		e.ClaimGeneration++
		e.LeaseUntil = sql.NullTime{Time: until, Valid: true}
		claimed = &e
		return nil
	})
	if err != nil {
		if s.mapRunConflict(err) == ErrRunClaimConflict {
			err = ErrOutboxConflict
		}
		return nil, err
	}
	return claimed, nil
}

func (s *dbStore) lockOutboxEvent(ctx context.Context, tx *sql.Tx, eventID string) (OutboxEvent, error) {
	query := outboxSelect + " WHERE event_id=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	e, err := scanOutboxEvent(tx.QueryRowContext(ctx, query, eventID))
	return e, mapErr(err, "lock outbox event")
}

func (s *dbStore) RetryOutboxDelivery(ctx context.Context, eventID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		e, err := s.lockOutboxEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if e.DeliveredAt.Valid {
			return ErrOutboxConflict
		}
		delay := min(time.Second<<min(e.Attempts, 9), 5*time.Minute)
		_, err = tx.ExecContext(ctx, "UPDATE platform_outbox SET attempts=attempts+1,next_attempt_at=?,claimed_by=NULL,lease_until=NULL WHERE event_id=?", executionNow().Add(delay), eventID)
		return mapErr(err, "retry outbox delivery")
	})
}

func (s *dbStore) ConfirmOutboxDelivery(ctx context.Context, eventID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		e, err := s.lockOutboxEvent(ctx, tx, eventID)
		if err != nil || e.DeliveredAt.Valid {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE platform_outbox SET delivered_at=?,claimed_by=NULL,lease_until=NULL WHERE event_id=?", executionNow(), eventID)
		return mapErr(err, "confirm outbox delivery")
	})
}

func (s *dbStore) AckOutboxGroup(ctx context.Context, eventID, consumerGroup string) error {
	if consumerGroup == "" {
		return fmt.Errorf("invalid outbox consumer group")
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.lockOutboxEvent(ctx, tx, eventID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO platform_outbox_acks (event_id,consumer_group,acked_at) VALUES (?,?,?)", eventID, consumerGroup, executionNow())
		if isUniqueViolation(err) {
			return nil
		}
		return mapErr(err, "ack outbox group")
	})
}

func scanV21String(row scanner) (string, error) {
	var value string
	err := row.Scan(&value)
	return value, err
}

func (s *dbStore) ListOutboxGroupAcks(ctx context.Context, eventID string) ([]string, error) {
	return listV21(ctx, s.db, scanV21String, "SELECT consumer_group FROM platform_outbox_acks WHERE event_id=? ORDER BY consumer_group", eventID)
}

func (s *dbStore) ListUnackedOutboxEvents(ctx context.Context, consumerGroup string, limit int) ([]OutboxEvent, error) {
	return listV21(ctx, s.db, scanOutboxEvent, outboxSelect+" WHERE delivered_at IS NULL AND NOT EXISTS (SELECT 1 FROM platform_outbox_acks AS a WHERE a.event_id=platform_outbox.event_id AND a.consumer_group=?) ORDER BY created_at,event_id LIMIT ?", consumerGroup, max(0, limit))
}
