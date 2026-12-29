package store

import (
	"context"
	"database/sql"
)

func migrateGatewayObservations(ctx context.Context, tx *sql.Tx, d dialect) error {
	table := tableSpec{name: "gateway_requests", primaryKey: []string{"observation_id"}, cols: []column{
		{name: "observation_id", kind: colText},
		{name: "execution_id", kind: colText},
		{name: "gateway_id", kind: colText},
		{name: "data", kind: colLong},
		{name: "used_by", kind: colText, nullable: true},
		{name: "created_at", kind: colTime},
	}}
	_, err := tx.ExecContext(ctx, d.createTable(table))
	if err != nil {
		return err
	}
	now := executionNow()
	if _, err = tx.ExecContext(ctx, `UPDATE task_approvals SET status='expired',expires_at=?,updated_at=?,revision=revision+1
		WHERE status IN ('pending','approved') AND approval_id IN (SELECT approval_id FROM executions e
		WHERE tool_name='kubectl' AND tool_version='1' AND run_id IS NOT NULL AND task_id IS NULL
		AND status IN ('pending_approval','approved','claimed')
		AND NOT EXISTS (SELECT 1 FROM execution_permits p WHERE p.execution_id=e.execution_id AND p.consumed_at IS NOT NULL))`, now, now); err != nil {
		return err
	}
	// Old unconsumed Web exec proposals have no Gateway proof. Do not invent
	// proof for them; preserve consumed/unknown executions for reconciliation.
	_, err = tx.ExecContext(ctx, `UPDATE executions SET status='canceled',lease_until=NULL,finished_at=?,revision=revision+1,updated_at=?
		WHERE tool_name='kubectl' AND tool_version='1' AND run_id IS NOT NULL AND task_id IS NULL
		AND status IN ('pending_approval','approved','claimed')
		AND NOT EXISTS (SELECT 1 FROM execution_permits p WHERE p.execution_id=executions.execution_id AND p.consumed_at IS NOT NULL)`, now, now)
	return err
}
