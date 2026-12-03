package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrExecutionClaimConflict = errors.New("store: execution claim conflict")

type ExecutionClaim struct {
	SessionID, ToolCallID, ExecutionID, UserID, ClusterID, ToolName, Arguments string
	Generation                                                                 int64
	LeaseUntil                                                                 time.Time
}

// ClaimExecution atomically leases an approved action. Expired leases can be
// reclaimed only while the action is still in claimed state.
func (s *dbStore) ClaimExecution(ctx context.Context, lease time.Duration) (*ExecutionClaim, error) {
	if lease <= 0 {
		return nil, fmt.Errorf("execution lease must be positive")
	}
	var claim *ExecutionClaim
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		query := `SELECT session_id, tool_call_id, execution_id, user_id, cluster_id, tool_name, arguments, claim_generation
 FROM tool_executions WHERE status = 'approved' OR (status = 'claimed' AND lease_until <= ?)
 ORDER BY created_at, session_id, tool_call_id LIMIT 1`
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		c := &ExecutionClaim{LeaseUntil: now.Add(lease)}
		err := tx.QueryRowContext(ctx, query, now).Scan(&c.SessionID, &c.ToolCallID, &c.ExecutionID, &c.UserID, &c.ClusterID, &c.ToolName, &c.Arguments, &c.Generation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE tool_executions SET status='claimed', claim_generation=claim_generation+1, lease_until=?
 WHERE session_id=? AND tool_call_id=? AND claim_generation=? AND
 (status='approved' OR (status='claimed' AND lease_until<=?))`, c.LeaseUntil, c.SessionID, c.ToolCallID, c.Generation, now)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrExecutionClaimConflict
		}
		c.Generation++
		claim = c
		return nil
	})
	return claim, err
}

// StartExecution fences expired claimants. Callers must recheck authorization
// and obtain execution permission before invoking this transition.
func (s *dbStore) StartExecution(ctx context.Context, claim ExecutionClaim) error {
	result, err := s.db.ExecContext(ctx, `UPDATE tool_executions SET status='running'
 WHERE session_id=? AND tool_call_id=? AND execution_id=? AND claim_generation=?
 AND status='claimed' AND lease_until>?`, claim.SessionID, claim.ToolCallID, claim.ExecutionID, claim.Generation, time.Now().UTC())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrExecutionClaimConflict
	}
	return nil
}
