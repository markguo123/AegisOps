package store

import (
	"context"
	"database/sql"
	"errors"
)

// PrepareWorkloadEnrollment only refreshes an unconsumed installation token.
// Existing identities, consumed tokens and revocations are never replaced.
func (s *dbStore) PrepareWorkloadEnrollment(ctx context.Context, e WorkloadEnrollment) error {
	if e.ID == "" || e.Principal == "" || len(e.BootstrapHash) != 64 || !e.BootstrapExpiresAt.After(executionNow()) {
		return ErrWorkloadIdentityConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := workloadEnrollmentSelect
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		previous, err := scanWorkloadEnrollment(tx.QueryRowContext(ctx, query, e.ID))
		if errors.Is(err, ErrNotFound) {
			_, err := tx.ExecContext(ctx, "INSERT INTO workload_enrollments (enrollment_id,principal,bootstrap_hash,bootstrap_expires_at,created_at,updated_at) VALUES (?,?,?,?,?,?)", e.ID, e.Principal, e.BootstrapHash, e.BootstrapExpiresAt.UTC(), executionNow(), executionNow())
			return mapErr(err, "prepare workload enrollment")
		}
		if err != nil {
			return err
		}
		if previous.Principal != e.Principal || previous.BootstrapHash != e.BootstrapHash || previous.RevokedAt.Valid {
			return ErrWorkloadIdentityConflict
		}
		if previous.ConsumedAt.Valid {
			return nil
		}
		_, err = tx.ExecContext(ctx, "UPDATE workload_enrollments SET bootstrap_expires_at=?,updated_at=?,revision=revision+1 WHERE enrollment_id=? AND bootstrap_hash=? AND consumed_at IS NULL AND revoked_at IS NULL", e.BootstrapExpiresAt.UTC(), executionNow(), e.ID, e.BootstrapHash)
		return err
	})
}
