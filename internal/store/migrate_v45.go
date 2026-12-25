package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateWebSessions persists the Web session token index so any API replica or
// resumed scan channel can recheck the original session, and binds scan access
// leases to the originating session hash.
func migrateWebSessions(ctx context.Context, tx *sql.Tx, d dialect) error {
	table := tableSpec{name: "web_sessions", primaryKey: []string{"token_hash"}, cols: []column{
		{name: "token_hash", kind: colText},
		{name: "user_id", kind: colText},
		{name: "source", kind: colText},
		{name: "session_version", kind: colInt, def: "0"},
		{name: "created_at", kind: colTime},
		{name: "last_active_at", kind: colTime},
		{name: "expires_at", kind: colTime},
	}}
	if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
		return fmt.Errorf("create table web_sessions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, d.addColumn("scan_access_leases", column{name: "session_hash", kind: colText, nullable: true})); err != nil && !d.isDuplicateColumnErr(err) {
		return err
	}
	if _, err := tx.ExecContext(ctx, d.createIndex("idx_web_sessions_user", "web_sessions", "user_id")); err != nil && !d.isDuplicateIndexErr(err) {
		return fmt.Errorf("create web session user index: %w", err)
	}
	return nil
}
