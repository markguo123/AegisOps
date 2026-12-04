package store

import (
	"context"
	"database/sql"
)

func (s *dbStore) RejectCanonicalExecutionStart(ctx context.Context, fence ExecutionFence, reason string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		status, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		now := executionNow()
		if status != "claimed" || !until.Valid || !until.Time.After(now) {
			return ErrExecutionClaimConflict
		}
		if err := requireUnconsumedExecution(ctx, tx, fence.ExecutionID); err != nil {
			return err
		}
		return executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `UPDATE executions SET
 status='rejected',status_reason=?,finished_at=?,updated_at=?,revision=revision+1
 WHERE execution_id=?`, reason, now, now, fence.ExecutionID)
	})
}
