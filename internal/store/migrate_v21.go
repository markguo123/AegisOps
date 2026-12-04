package store

import (
	"context"
	"database/sql"
	"fmt"
)

var schemaV21 = []tableSpec{
	{name: "task_events", primaryKey: []string{"task_id", "seq"}, cols: []column{
		{name: "task_id", kind: colText},
		{name: "seq", kind: colInt},
		{name: "event_id", kind: colText, unique: true},
		{name: "type", kind: colText},
		{name: "payload", kind: colLong},
		{name: "created_at", kind: colTime},
	}},
	{name: "platform_outbox", primaryKey: []string{"event_id"}, cols: []column{
		{name: "event_id", kind: colText},
		{name: "aggregate_type", kind: colText},
		{name: "aggregate_id", kind: colText},
		{name: "revision", kind: colInt},
		{name: "type", kind: colText},
		{name: "payload", kind: colLong},
		{name: "created_at", kind: colTime},
		{name: "next_attempt_at", kind: colTime},
		{name: "attempts", kind: colInt, def: "0"},
		{name: "lease_until", kind: colTimeOrNull},
		{name: "claimed_by", kind: colText, nullable: true},
		{name: "delivered_at", kind: colTimeOrNull},
	}},
	{name: "platform_outbox_acks", primaryKey: []string{"event_id", "consumer_group"}, cols: []column{
		{name: "event_id", kind: colText},
		{name: "consumer_group", kind: colText},
		{name: "acked_at", kind: colTime},
	}},
	{name: "api_idempotency", primaryKey: []string{"principal", "method", "path", "idem_key"}, cols: []column{
		{name: "principal", kind: colText},
		{name: "method", kind: colText},
		{name: "path", kind: colText},
		{name: "idem_key", kind: colText},
		{name: "fingerprint", kind: colText},
		{name: "response", kind: colLong, nullable: true},
		{name: "status_code", kind: colInt, nullable: true},
		{name: "created_at", kind: colTime},
		{name: "expires_at", kind: colTime},
	}},
}

var schemaV21Indexes = []indexSpec{
	{name: "idx_task_events_created", table: "task_events", cols: "created_at"},
	{name: "idx_platform_outbox_claim", table: "platform_outbox", cols: "delivered_at, next_attempt_at"},
	{name: "idx_api_idempotency_expiry", table: "api_idempotency", cols: "expires_at"},
}

func migrateV21(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, table := range schemaV21 {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return fmt.Errorf("create table %s: %w", table.name, err)
		}
	}
	for _, idx := range schemaV21Indexes {
		if _, err := tx.ExecContext(ctx, d.createIndex(idx.name, idx.table, idx.cols)); err != nil && !d.isDuplicateIndexErr(err) {
			return fmt.Errorf("create index %s: %w", idx.name, err)
		}
	}
	return nil
}
