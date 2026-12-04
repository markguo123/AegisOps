package store

import (
	"context"
	"database/sql"
	"fmt"
)

var schemaV22 = []tableSpec{
	{name: "artifacts", primaryKey: []string{"artifact_id"}, cols: []column{
		{name: "artifact_id", kind: colText},
		{name: "execution_id", kind: colText},
		{name: "task_id", kind: colText, nullable: true},
		{name: "path", kind: colText},
		{name: "media_type", kind: colText},
		{name: "size", kind: colInt},
		{name: "sha256", kind: colText},
		{name: "status", kind: colText},
		{name: "object_ref", kind: colText},
		{name: "retention_until", kind: colTime},
		{name: "created_at", kind: colTime},
	}},
	{name: "hosts", primaryKey: []string{"host_id"}, cols: []column{
		{name: "host_id", kind: colText},
		{name: "cluster_id", kind: colText, nullable: true},
		{name: "node_uid", kind: colText},
		{name: "display_name", kind: colText},
		{name: "receptor_node_id", kind: colText},
		{name: "device_cert_fingerprint", kind: colText},
		{name: "enroll_status", kind: colText},
		{name: "agent_version", kind: colText},
		{name: "last_heartbeat_at", kind: colTimeOrNull},
		{name: "last_receipt_at", kind: colTimeOrNull},
		{name: "revoked_at", kind: colTimeOrNull},
		{name: "revision", kind: colInt},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
	{name: "scripts", primaryKey: []string{"script_id"}, cols: []column{
		{name: "script_id", kind: colText},
		{name: "name", kind: colText},
		{name: "description", kind: colLong},
		{name: "enabled", kind: colInt, def: "1"},
		{name: "latest_version", kind: colInt, def: "0"},
		{name: "revision", kind: colInt},
		{name: "created_at", kind: colTime},
		{name: "updated_at", kind: colTime},
	}},
	{name: "script_versions", primaryKey: []string{"script_id", "version"}, cols: []column{
		{name: "script_id", kind: colText},
		{name: "version", kind: colInt},
		{name: "content_ref", kind: colText},
		{name: "content_sha256", kind: colText},
		{name: "runtime", kind: colLong},
		{name: "dependency_spec", kind: colLong},
		{name: "parameter_schema", kind: colLong},
		{name: "artifact_policy", kind: colLong},
		{name: "created_by", kind: colText},
		{name: "created_at", kind: colTime},
	}},
}

var schemaV22Indexes = []indexSpec{
	{name: "uk_hosts_cluster_node", table: "hosts", cols: "cluster_id, node_uid", unique: true},
	{name: "idx_artifacts_execution", table: "artifacts", cols: "execution_id"},
	{name: "idx_artifacts_retention", table: "artifacts", cols: "status, retention_until"},
}

func migrateV22(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, table := range schemaV22 {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return fmt.Errorf("create table %s: %w", table.name, err)
		}
	}
	for _, idx := range schemaV22Indexes {
		ddl := d.createIndex
		if idx.unique {
			ddl = d.createUniqueIndex
		}
		if _, err := tx.ExecContext(ctx, ddl(idx.name, idx.table, idx.cols)); err != nil && !d.isDuplicateIndexErr(err) {
			return fmt.Errorf("create index %s: %w", idx.name, err)
		}
	}
	return nil
}
