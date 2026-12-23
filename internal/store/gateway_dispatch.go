package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrGatewayDispatchConflict = errors.New("store: gateway dispatch already admitted or invalid")

func migrateGatewayDispatch(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, c := range []column{{name: "forwarded_at", kind: colTimeOrNull}, {name: "forward_digest", kind: colText, nullable: true}, {name: "forward_gateway", kind: colText, nullable: true}} {
		if _, err := tx.ExecContext(ctx, d.addColumn("execution_permits", c)); err != nil && !d.isDuplicateColumnErr(err) {
			return err
		}
	}
	// Pre-upgrade consumed permits may already have reached the target. They
	// cannot acquire a fresh forwarding admission after upgrading. This marker
	// is a conservative tombstone, not evidence of a confirmed target write.
	_, err := tx.ExecContext(ctx, "UPDATE execution_permits SET forwarded_at=consumed_at,forward_gateway='legacy-unknown' WHERE consumed_at IS NOT NULL AND forwarded_at IS NULL")
	return err
}

type GatewayDispatchStore interface {
	AdmitGatewayDispatch(context.Context, ExecutionFence, string, string, string, string, string) error
}

// Admission is deliberately NOT replayable as a new forwarding permission.
// A lost response leaves an unknown dispatch, never an authorization to resend.
func (s *dbStore) AdmitGatewayDispatch(ctx context.Context, fence ExecutionFence, leaseID, permitID, dispatchID, digest, gateway string) error {
	if leaseID == "" || permitID == "" || dispatchID == "" || digest == "" || gateway == "" {
		return ErrGatewayDispatchConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		status, spec, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		now := executionNow()
		if status != "claimed" && status != "running" || !until.Valid || !until.Time.After(now) {
			return ErrExecutionClaimConflict
		}
		query := "SELECT execution_id,expires_at,revoked_at FROM target_access_leases WHERE lease_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var executionID string
		var expires time.Time
		var revoked sql.NullTime
		if err := tx.QueryRowContext(ctx, query, leaseID).Scan(&executionID, &expires, &revoked); err != nil {
			return mapErr(err, "lock gateway lease")
		}
		if executionID != fence.ExecutionID || revoked.Valid || !expires.After(now) {
			return ErrTargetLeaseConflict
		}
		permit, err := readExecutionPermit(ctx, tx.QueryRowContext, permitID, dispatchID)
		if err != nil {
			return err
		}
		if permit.ExecutionID != fence.ExecutionID || permit.ClaimGeneration != fence.Generation || permit.SpecDigest != spec || permit.TargetLeaseRef != leaseID || !permit.ConsumedAt.Valid || !permit.ExpiresAt.After(now) {
			return ErrGatewayDispatchConflict
		}
		return executionAffected(ErrGatewayDispatchConflict, tx.ExecContext, ctx, "UPDATE execution_permits SET forwarded_at=?,forward_digest=?,forward_gateway=?,revision=revision+1,updated_at=? WHERE permit_id=? AND forwarded_at IS NULL", now, digest, gateway, now, permitID)
	})
}
