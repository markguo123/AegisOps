package store

import (
	"context"
	"database/sql"
	"fmt"
)

var schemaV20 = []tableSpec{
	{name: "tasks", primaryKey: []string{"task_id"}, cols: []column{
		{name: "task_id", kind: colText},
		{name: "title", kind: colText},
		{name: "goal", kind: colLong},
		{name: "owner_id", kind: colText},
		{name: "status", kind: colText},
		{name: "wait_reason", kind: colText, def: "''"},
		{name: "source_type", kind: colText, def: "''"},
		{name: "source_ref", kind: colText, def: "''"},
		{name: "completion_criteria", kind: colLong, def: "'[]'"},
		{name: "scope", kind: colLong, def: "'{}'"},
		{name: "active_run_id", kind: colText, nullable: true},
		{name: "latest_review_id", kind: colText, nullable: true},
		{name: "revision", kind: colInt, def: "1"},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
	{name: "task_targets", primaryKey: []string{"task_id", "target_type", "target_id"}, cols: []column{
		{name: "task_id", kind: colText},
		{name: "target_type", kind: colText},
		{name: "target_id", kind: colText},
		{name: "namespace", kind: colText, nullable: true},
		{name: "created_at", kind: colTime},
	}},
	{name: "task_runs", primaryKey: []string{"run_id"}, cols: []column{
		{name: "run_id", kind: colText},
		{name: "task_id", kind: colText},
		{name: "session_id", kind: colText, nullable: true},
		{name: "turn_id", kind: colText, nullable: true},
		{name: "status", kind: colText},
		{name: "input", kind: colLong, def: "'{}'"},
		{name: "model_id", kind: colText, def: "''"},
		{name: "skills", kind: colLong, def: "'[]'"},
		{name: "checkpoint_cursor", kind: colInt, def: "0"},
		{name: "claimed_by", kind: colText, nullable: true},
		{name: "claim_generation", kind: colInt, def: "0"},
		{name: "lease_until", kind: colTimeOrNull},
		{name: "summary", kind: colLong, nullable: true},
		{name: "status_reason", kind: colText, nullable: true},
		{name: "revision", kind: colInt, def: "1"},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
	{name: "run_checkpoints", primaryKey: []string{"run_id", "cursor"}, cols: []column{
		{name: "run_id", kind: colText},
		{name: "cursor", kind: colInt},
		{name: "checkpoint", kind: colLong},
		{name: "created_at", kind: colTime},
	}},
	{name: "task_comments", primaryKey: []string{"comment_id"}, cols: []column{
		{name: "comment_id", kind: colText},
		{name: "task_id", kind: colText},
		{name: "author_id", kind: colText},
		{name: "body", kind: colLong},
		{name: "execution_id", kind: colText, nullable: true},
		{name: "evidence_refs", kind: colLong, def: "'[]'"},
		{name: "created_at", kind: colTime},
	}},
	{name: "task_reviews", primaryKey: []string{"review_id"}, cols: []column{
		{name: "review_id", kind: colText},
		{name: "task_id", kind: colText},
		{name: "reviewer_id", kind: colText},
		{name: "conclusion", kind: colText},
		{name: "reason", kind: colLong},
		{name: "evidence_refs", kind: colLong, def: "'[]'"},
		{name: "created_at", kind: colTime},
	}},
	{name: "task_shares", primaryKey: []string{"task_id", "user_id"}, cols: []column{
		{name: "task_id", kind: colText},
		{name: "user_id", kind: colText},
		{name: "granted_by", kind: colText},
		{name: "rights", kind: colText},
		{name: "created_at", kind: colTime},
	}},
	{name: "task_approvals", primaryKey: []string{"approval_id"}, cols: []column{
		{name: "approval_id", kind: colText},
		{name: "task_id", kind: colText},
		{name: "run_id", kind: colText},
		{name: "proposer", kind: colText},
		{name: "actor_id", kind: colText},
		{name: "execution_ids", kind: colLong, def: "'[]'"},
		{name: "spec_digest", kind: colText},
		{name: "risk_summary", kind: colLong, def: "''"},
		{name: "checks", kind: colLong, def: "'[]'"},
		{name: "status", kind: colText, def: "'pending'"},
		{name: "decided_by", kind: colText, nullable: true},
		{name: "decided_at", kind: colTimeOrNull},
		{name: "expires_at", kind: colTime},
		{name: "revision", kind: colInt, def: "1"},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
}

var schemaV20Indexes = []indexSpec{
	{name: "idx_tasks_owner_status", table: "tasks", cols: "owner_id, status, created_at"},
	{name: "idx_tasks_status", table: "tasks", cols: "status, created_at"},
	{name: "idx_task_targets_target", table: "task_targets", cols: "target_type, target_id"},
	{name: "idx_task_runs_claim", table: "task_runs", cols: "status, lease_until, created_at"},
	{name: "idx_task_runs_task", table: "task_runs", cols: "task_id, status, created_at"},
	{name: "idx_task_approvals_task", table: "task_approvals", cols: "task_id, status"},
	{name: "idx_task_approvals_expiry", table: "task_approvals", cols: "status, expires_at"},
	{name: "idx_task_comments_task", table: "task_comments", cols: "task_id, created_at"},
	{name: "idx_task_reviews_task", table: "task_reviews", cols: "task_id"},
	{name: "idx_task_shares_user", table: "task_shares", cols: "user_id"},
}

func migrateV20(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, table := range schemaV20 {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return fmt.Errorf("create table %s: %w", table.name, err)
		}
	}
	for _, idx := range schemaV20Indexes {
		if _, err := tx.ExecContext(ctx, d.createIndex(idx.name, idx.table, idx.cols)); err != nil && !d.isDuplicateIndexErr(err) {
			return fmt.Errorf("create index %s: %w", idx.name, err)
		}
	}
	return nil
}
