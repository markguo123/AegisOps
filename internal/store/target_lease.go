package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var ErrTargetLeaseConflict = errors.New("store: target lease conflict")

type TargetAccessLease struct {
	LeaseID, ExecutionID, ClusterID, Constraints string
	IssuedAt, ExpiresAt                          time.Time
	RevokedAt, AckAt                             sql.NullTime
	RevocationID                                 sql.NullString
	Revision                                     int64
}

type TargetAccessLeaseStore interface {
	CreateTargetAccessLease(context.Context, ExecutionFence, TargetAccessLease) error
	GetTargetAccessLease(context.Context, string) (*TargetAccessLease, error)
	RevokeTargetAccessLease(context.Context, string, string) error
}

// CreateTargetAccessLease fences issuance against the current execution holder.
// Constraints must be constructed by the control plane after authorization.
func (s *dbStore) CreateTargetAccessLease(ctx context.Context, fence ExecutionFence, lease TargetAccessLease) error {
	now := executionNow()
	if lease.LeaseID == "" || lease.ExecutionID != fence.ExecutionID || lease.ClusterID == "" || !json.Valid([]byte(lease.Constraints)) || !lease.ExpiresAt.After(now) || lease.ExpiresAt.After(now.Add(120*time.Second)) {
		return ErrTargetLeaseConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		status, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		now := executionNow()
		if status != "claimed" || !until.Valid || !until.Time.After(now) || !lease.ExpiresAt.After(now) || lease.ExpiresAt.After(until.Time) {
			return ErrTargetLeaseConflict
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO target_access_leases (lease_id,execution_id,cluster_id,`constraints`,issued_at,expires_at,revision,created_at,updated_at) VALUES (?,?,?,?,?,?,1,?,?)", lease.LeaseID, lease.ExecutionID, lease.ClusterID, lease.Constraints, now, lease.ExpiresAt.UTC(), now, now)
		return mapErr(err, "create target access lease")
	})
}

func (s *dbStore) GetTargetAccessLease(ctx context.Context, id string) (*TargetAccessLease, error) {
	var lease TargetAccessLease
	err := s.db.QueryRowContext(ctx, "SELECT lease_id,execution_id,cluster_id,`constraints`,issued_at,expires_at,revoked_at,revocation_id,ack_at,revision FROM target_access_leases WHERE lease_id=?", id).Scan(&lease.LeaseID, &lease.ExecutionID, &lease.ClusterID, &lease.Constraints, &lease.IssuedAt, &lease.ExpiresAt, &lease.RevokedAt, &lease.RevocationID, &lease.AckAt, &lease.Revision)
	if err != nil {
		return nil, mapErr(err, "get target access lease")
	}
	return &lease, nil
}

// RevokeTargetAccessLease is irreversible. Replaying the same revocation is
// idempotent, while replacing an already committed revocation is rejected.
func (s *dbStore) RevokeTargetAccessLease(ctx context.Context, id, revocationID string) error {
	if id == "" || revocationID == "" {
		return ErrTargetLeaseConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT revocation_id,revision,execution_id FROM target_access_leases WHERE lease_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var previous sql.NullString
		var revision int64
		var executionID string
		if err := tx.QueryRowContext(ctx, query, id).Scan(&previous, &revision, &executionID); err != nil {
			return mapErr(err, "lock target access lease")
		}
		if previous.Valid {
			if previous.String == revocationID {
				return nil
			}
			return ErrTargetLeaseConflict
		}
		now := executionNow()
		if err := executionAffected(ErrTargetLeaseConflict, tx.ExecContext, ctx, "UPDATE target_access_leases SET revoked_at=?,revocation_id=?,revision=revision+1,updated_at=? WHERE lease_id=? AND revoked_at IS NULL", now, revocationID, now, id); err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"leaseId": id, "executionId": executionID, "revocationId": revocationID, "revision": revision + 1})
		if err != nil {
			return err
		}
		return insertOutboxEvent(ctx, tx, OutboxEvent{EventID: rand.Text(), AggregateType: "target_access_lease", AggregateID: id, Revision: revision + 1, Type: "access_lease.revoked", Payload: string(payload), CreatedAt: now, NextAttemptAt: now})
	})
}
