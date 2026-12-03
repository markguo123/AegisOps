package store

import (
	"context"
	"database/sql"
)

var schemaV19 = []tableSpec{
	{name: "executions", primaryKey: []string{"execution_id"}, cols: []column{
		{name: "execution_id", kind: colText},
		{name: "task_id", kind: colText, nullable: true},
		{name: "run_id", kind: colText, nullable: true},
		{name: "tool_call_id", kind: colText, nullable: true},
		{name: "session_id", kind: colText, nullable: true},
		{name: "approval_id", kind: colText},
		{name: "actor_id", kind: colText},
		{name: "executor_type", kind: colText},
		{name: "tool_name", kind: colText},
		{name: "tool_version", kind: colText},
		{name: "arguments", kind: colLong},
		{name: "target", kind: colLong},
		{name: "identity_ref", kind: colLong},
		{name: "output_policy", kind: colLong},
		{name: "content_refs", kind: colLong},
		{name: "credential_version", kind: colText},
		{name: "spec_digest", kind: colText},
		{name: "status", kind: colText},
		{name: "claim_generation", kind: colInt, def: "0"},
		{name: "claimed_by", kind: colText, nullable: true},
		{name: "lease_until", kind: colTimeOrNull},
		{name: "dispatch_id", kind: colText, nullable: true},
		{name: "job_uid", kind: colText, nullable: true},
		{name: "unit_id", kind: colText, nullable: true},
		{name: "result_summary", kind: colLong, nullable: true},
		{name: "evidence_refs", kind: colLong, nullable: true},
		{name: "artifact_refs", kind: colLong, nullable: true},
		{name: "review_conclusion", kind: colText, nullable: true},
		{name: "review_reason", kind: colText, nullable: true},
		{name: "status_reason", kind: colText, nullable: true},
		{name: "started_at", kind: colTimeOrNull},
		{name: "finished_at", kind: colTimeOrNull},
		{name: "revision", kind: colInt, def: "1"},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
	{name: "execution_permits", primaryKey: []string{"permit_id"}, cols: []column{
		{name: "permit_id", kind: colText},
		{name: "execution_id", kind: colText},
		{name: "claim_generation", kind: colInt},
		{name: "spec_digest", kind: colText},
		{name: "target_lease_ref", kind: colText, nullable: true},
		{name: "expires_at", kind: colTime},
		{name: "consumed_at", kind: colTimeOrNull},
		{name: "dispatch_id", kind: colText, unique: true, nullable: true},
		{name: "revision", kind: colInt, def: "1"},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
	{name: "execution_results", primaryKey: []string{"execution_id", "result_id"}, cols: []column{
		{name: "execution_id", kind: colText},
		{name: "result_id", kind: colText},
		{name: "status", kind: colText},
		{name: "summary", kind: colLong},
		{name: "evidence_refs", kind: colLong},
		{name: "output_ref", kind: colText, nullable: true},
		{name: "submitted_by", kind: colText},
		{name: "created_at", kind: colTime},
	}},
	{name: "execution_events", primaryKey: []string{"execution_id", "idx"}, cols: []column{
		{name: "execution_id", kind: colText},
		{name: "idx", kind: colInt},
		{name: "event_id", kind: colText, unique: true},
		{name: "type", kind: colText},
		{name: "data", kind: colLong},
		{name: "created_at", kind: colTime},
	}},
	{name: "target_access_leases", primaryKey: []string{"lease_id"}, cols: []column{
		{name: "lease_id", kind: colText},
		{name: "execution_id", kind: colText},
		{name: "cluster_id", kind: colText},
		{name: "constraints", kind: colLong},
		{name: "issued_at", kind: colTime},
		{name: "expires_at", kind: colTime},
		{name: "revoked_at", kind: colTimeOrNull},
		{name: "revocation_id", kind: colText, nullable: true},
		{name: "ack_at", kind: colTimeOrNull},
		{name: "revision", kind: colInt, def: "1"},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
}

func migrateV19(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, table := range schemaV19 {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return err
		}
	}
	for _, index := range []indexSpec{
		{name: "idx_executions_claim", table: "executions", cols: "executor_type, status, lease_until, created_at"},
		{name: "idx_executions_task", table: "executions", cols: "task_id, status, created_at"},
		{name: "uk_executions_session_call", table: "executions", cols: "session_id, tool_call_id", unique: true},
		{name: "uk_executions_run_call", table: "executions", cols: "run_id, tool_call_id", unique: true},
		{name: "idx_execution_permits_consumed", table: "execution_permits", cols: "execution_id, consumed_at"},
	} {
		ddl := d.createIndex
		if index.unique {
			ddl = d.createUniqueIndex
		}
		if _, err := tx.ExecContext(ctx, ddl(index.name, index.table, index.cols)); err != nil && !d.isDuplicateIndexErr(err) {
			return err
		}
	}
	return nil
}
