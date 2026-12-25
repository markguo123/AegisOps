package store

import (
	"context"
	"database/sql"
	"time"
)

// migrateLegacyPodDispatch preserves execution history and prevents permits
// minted for the retired tools from being dispatched after the upgrade.
func migrateLegacyPodDispatch(ctx context.Context, tx *sql.Tx, _ dialect) error {
	now := time.Now().UTC()
	const legacy = "tool_name IN ('exec_pod','prepare_pod_exec')"
	if _, err := tx.ExecContext(ctx, `UPDATE target_access_leases
		SET revoked_at=?,revocation_id='v41-legacy-pod-dispatch',updated_at=?,revision=revision+1
		WHERE revoked_at IS NULL AND execution_id IN (SELECT execution_id FROM executions WHERE `+legacy+`)`, now, now); err != nil {
		return err
	}

	// A consumed permit is evidence of possible dispatch. Preserve the record
	// and route it to reconciliation even if its status is still claimed.
	if _, err := tx.ExecContext(ctx, `UPDATE executions
		SET status='needs_review',lease_until=?,updated_at=?,revision=revision+1
		WHERE `+legacy+` AND (status IN ('running','canceling') OR
			(status='claimed' AND EXISTS (SELECT 1 FROM execution_permits
			WHERE execution_permits.execution_id=executions.execution_id AND consumed_at IS NOT NULL)))`, now, now); err != nil {
		return err
	}

	_, err := tx.ExecContext(ctx, `UPDATE executions
		SET status='canceled',lease_until=NULL,finished_at=?,updated_at=?,revision=revision+1
		WHERE `+legacy+` AND status IN ('pending_approval','approved','claimed')`, now, now)
	return err
}
