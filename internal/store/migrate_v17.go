package store

import (
	"context"
	"database/sql"
)

func migrateV17(ctx context.Context, tx *sql.Tx, d dialect) error {
	executions := tableSpec{
		name: "tool_executions",
		cols: []column{
			{name: "session_id", kind: colText},
			{name: "tool_call_id", kind: colText},
			{name: "execution_id", kind: colText},
			{name: "approval_id", kind: colText},
			{name: "user_id", kind: colText},
			{name: "cluster_id", kind: colText},
			{name: "tool_name", kind: colText},
			{name: "arguments", kind: colLong},
			{name: "status", kind: colText},
			{name: "claim_generation", kind: colInt, def: "0"},
			{name: "lease_until", kind: colTimeOrNull},
			{name: "created_at", kind: colTime},
		},
		primaryKey: []string{"session_id", "tool_call_id"},
	}
	_, err := tx.ExecContext(ctx, d.createTable(executions))
	return err
}
