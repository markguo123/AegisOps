package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrExecutionPermitConflict = errors.New("store: execution permit conflict")

const executionPermitTTL = 120 * time.Second

type ExecutionPermit struct {
	PermitID, ExecutionID, SpecDigest, TargetLeaseRef, DispatchID string
	ClaimGeneration                                               int64
	CreatedAt, ExpiresAt                                          time.Time
	ConsumedAt                                                    sql.NullTime
	Revision                                                      int64
}

func (s *dbStore) IssueExecutionPermit(ctx context.Context, fence ExecutionFence, permitID, specDigest, targetLeaseRef string) (*ExecutionPermit, error) {
	if permitID == "" || specDigest == "" {
		return nil, ErrExecutionPermitConflict
	}
	var permit *ExecutionPermit
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		permit, err = s.issueExecutionPermitTx(ctx, tx, fence, permitID, specDigest, targetLeaseRef)
		return err
	})
	return permit, err
}

func (s *dbStore) issueExecutionPermitTx(ctx context.Context, tx *sql.Tx, fence ExecutionFence, permitID, specDigest, targetLeaseRef string) (*ExecutionPermit, error) {
	status, digest, until, err := s.lockCanonicalExecution(ctx, tx, fence)
	if err != nil {
		return nil, err
	}
	now := executionNow()
	if status != "claimed" || !until.Valid || !until.Time.After(now) {
		return nil, ErrExecutionClaimConflict
	}
	if digest != specDigest {
		return nil, ErrExecutionPermitConflict
	}
	if err := requireUnconsumedExecution(ctx, tx, fence.ExecutionID); err != nil {
		return nil, err
	}
	permit := ExecutionPermit{PermitID: permitID, ExecutionID: fence.ExecutionID, ClaimGeneration: fence.Generation, SpecDigest: digest, TargetLeaseRef: targetLeaseRef, CreatedAt: now, ExpiresAt: now.Add(executionPermitTTL), Revision: 1}
	_, err = tx.ExecContext(ctx, `INSERT INTO execution_permits (permit_id,execution_id,claim_generation,spec_digest,target_lease_ref,expires_at,created_at,updated_at)
 VALUES (?,?,?,?,?,?,?,?)`, permitID, fence.ExecutionID, fence.Generation, digest, optionalExecutionText(targetLeaseRef), permit.ExpiresAt, now, now)
	return &permit, mapErr(err, "issue execution permit")
}

func requireUnconsumedExecution(ctx context.Context, tx *sql.Tx, executionID string) error {
	var found int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_permits WHERE execution_id=? AND consumed_at IS NOT NULL LIMIT 1`, executionID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrExecutionPermitConflict
}

func readExecutionPermit(ctx context.Context, query func(context.Context, string, ...any) *sql.Row, permitID, dispatchID string) (*ExecutionPermit, error) {
	statement := `SELECT permit_id,execution_id,claim_generation,spec_digest,COALESCE(target_lease_ref,''),expires_at,
 consumed_at,COALESCE(dispatch_id,''),created_at,revision FROM execution_permits WHERE `
	var args []any
	if permitID != "" {
		statement += "permit_id=?"
		args = append(args, permitID)
	}
	if dispatchID != "" {
		if len(args) > 0 {
			statement += " AND "
		}
		statement += "dispatch_id=?"
		args = append(args, dispatchID)
	}
	if len(args) == 0 {
		return nil, ErrExecutionPermitConflict
	}
	var permit ExecutionPermit
	err := query(ctx, statement, args...).Scan(&permit.PermitID, &permit.ExecutionID, &permit.ClaimGeneration, &permit.SpecDigest, &permit.TargetLeaseRef, &permit.ExpiresAt, &permit.ConsumedAt, &permit.DispatchID, &permit.CreatedAt, &permit.Revision)
	if err != nil {
		return nil, mapErr(err, "get execution permit")
	}
	return &permit, nil
}

func (s *dbStore) GetExecutionPermit(ctx context.Context, permitID, dispatchID string) (*ExecutionPermit, error) {
	return readExecutionPermit(ctx, s.db.QueryRowContext, permitID, dispatchID)
}

func (s *dbStore) ConsumeExecutionPermit(ctx context.Context, fence ExecutionFence, permitID, dispatchID string) (*ExecutionPermit, error) {
	if permitID == "" || dispatchID == "" {
		return nil, ErrExecutionPermitConflict
	}
	var consumed *ExecutionPermit
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		consumed, err = s.consumeExecutionPermitTx(ctx, tx, fence, permitID, dispatchID)
		return err
	})
	return consumed, err
}
func (s *dbStore) consumeExecutionPermitTx(ctx context.Context, tx *sql.Tx, fence ExecutionFence, permitID, dispatchID string) (*ExecutionPermit, error) {
	status, digest, until, err := s.lockCanonicalExecution(ctx, tx, fence)
	if err != nil {
		return nil, err
	}
	permit, err := readExecutionPermit(ctx, tx.QueryRowContext, permitID, "")
	if err != nil {
		return nil, err
	}
	if permit.ExecutionID != fence.ExecutionID || permit.ClaimGeneration != fence.Generation || permit.SpecDigest != digest {
		return nil, ErrExecutionPermitConflict
	}
	if permit.ConsumedAt.Valid {
		if permit.DispatchID != dispatchID {
			return nil, ErrExecutionPermitConflict
		}
		return permit, nil
	}
	now := executionNow()
	if status != "claimed" || !until.Valid || !until.Time.After(now) {
		return nil, ErrExecutionClaimConflict
	}
	if err := requireUnconsumedExecution(ctx, tx, fence.ExecutionID); err != nil {
		return nil, err
	}
	err = executionAffected(ErrExecutionPermitConflict, tx.ExecContext, ctx, `UPDATE execution_permits SET consumed_at=?,dispatch_id=?,revision=revision+1,updated_at=?
 WHERE permit_id=? AND consumed_at IS NULL AND expires_at>?`, now, dispatchID, now, permitID, now)
	if isUniqueViolation(err) {
		return nil, ErrExecutionPermitConflict
	}
	if err != nil {
		return nil, err
	}
	return readExecutionPermit(ctx, tx.QueryRowContext, permitID, dispatchID)
}

func (s *dbStore) StartCanonicalExecution(ctx context.Context, fence ExecutionFence, permitID, dispatchID, jobUID, unitID string) error {
	if permitID == "" || dispatchID == "" {
		return ErrExecutionPermitConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		return s.startCanonicalExecutionTx(ctx, tx, fence, permitID, dispatchID, jobUID, unitID)
	})
}
func (s *dbStore) startCanonicalExecutionTx(ctx context.Context, tx *sql.Tx, fence ExecutionFence, permitID, dispatchID, jobUID, unitID string) error {
	status, digest, until, err := s.lockCanonicalExecution(ctx, tx, fence)
	if err != nil {
		return err
	}
	now := executionNow()
	if status != "claimed" || !until.Valid || !until.Time.After(now) {
		return ErrExecutionClaimConflict
	}
	permit, err := readExecutionPermit(ctx, tx.QueryRowContext, permitID, dispatchID)
	if err != nil {
		return err
	}
	if !permit.ConsumedAt.Valid || permit.ExecutionID != fence.ExecutionID || permit.ClaimGeneration != fence.Generation || permit.SpecDigest != digest {
		return ErrExecutionPermitConflict
	}
	return executionAffected(ErrExecutionClaimConflict, tx.ExecContext, ctx, `UPDATE executions SET status='running', dispatch_id=?,job_uid=?,unit_id=?,
 started_at=?,updated_at=?,revision=revision+1 WHERE execution_id=?`, dispatchID, optionalExecutionText(jobUID), optionalExecutionText(unitID), now, now, fence.ExecutionID)
}
