package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateGoalVersions binds runs, approvals and execution specs to an explicit
// goal version and records server-verifiable auto read-only policy decisions.
func migrateGoalVersions(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, c := range []column{
		{name: "goal_id", kind: colText, nullable: true},
		{name: "goal_version", kind: colInt, def: "0"},
		{name: "step_id", kind: colText, nullable: true},
		{name: "budget_used", kind: colInt, def: "0"},
		{name: "next_check_at", kind: colTimeOrNull},
		{name: "deadline", kind: colTimeOrNull},
	} {
		if _, err := tx.ExecContext(ctx, d.addColumn("task_runs", c)); err != nil && !d.isDuplicateColumnErr(err) {
			return err
		}
	}
	for _, c := range []column{
		{name: "origin_type", kind: colText, nullable: true},
		{name: "origin_id", kind: colText, nullable: true},
		{name: "goal_id", kind: colText, nullable: true},
		{name: "goal_version", kind: colInt, def: "0"},
		{name: "step_id", kind: colText, nullable: true},
		{name: "approval_kind", kind: colText, def: "'human'"},
	} {
		if _, err := tx.ExecContext(ctx, d.addColumn("executions", c)); err != nil && !d.isDuplicateColumnErr(err) {
			return err
		}
	}
	tables := []tableSpec{
		{name: "goal_heads", primaryKey: []string{"goal_id"}, cols: []column{
			{name: "goal_id", kind: colText},
			{name: "origin_type", kind: colText},
			{name: "owner_id", kind: colText},
			{name: "goal_version", kind: colInt, def: "1"},
			{name: "revision", kind: colInt, def: "1"},
			{name: "active_run_id", kind: colText, nullable: true},
			{name: "next_check_at", kind: colTimeOrNull},
			{name: "deadline", kind: colTimeOrNull},
			{name: "event_watermark", kind: colInt, def: "0"},
			{name: "created_at", kind: colTime},
			{name: "updated_at", kind: colTime},
		}},
		{name: "auto_read_decisions", primaryKey: []string{"decision_id"}, cols: []column{
			{name: "decision_id", kind: colText},
			{name: "execution_id", kind: colText},
			{name: "actor_id", kind: colText},
			{name: "tool_name", kind: colText},
			{name: "tool_version", kind: colText},
			{name: "arguments_digest", kind: colText},
			{name: "target_digest", kind: colText},
			{name: "policy", kind: colText},
			{name: "expires_at", kind: colTime},
			{name: "created_at", kind: colTime},
		}},
	}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return fmt.Errorf("create table %s: %w", table.name, err)
		}
	}
	for _, idx := range []indexSpec{
		{name: "idx_goal_heads_next_check", table: "goal_heads", cols: "next_check_at"},
		{name: "idx_goal_heads_active_run", table: "goal_heads", cols: "active_run_id"},
	} {
		if _, err := tx.ExecContext(ctx, d.createIndex(idx.name, idx.table, idx.cols)); err != nil && !d.isDuplicateIndexErr(err) {
			return fmt.Errorf("create index %s: %w", idx.name, err)
		}
	}
	return nil
}
