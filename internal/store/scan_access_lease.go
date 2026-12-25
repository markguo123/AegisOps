package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var ErrScanLeaseDenied = errors.New("store: scan access lease denied")

type ScanAccessLease struct {
	ScanRunID, ClusterID, ActorID, CredentialVersion, Coverage string
	SessionHash                                                string
	ExpiresAt                                                  time.Time
}

type ScanAccessLeaseStore interface {
	CreateScanAccessLease(context.Context, ScanAccessLease) error
	ActiveScanAccessLease(context.Context, string) (ScanAccessLease, error)
	RevokeScanAccessLease(context.Context, string) error
}

func migrateScanAccessLeases(ctx context.Context, tx *sql.Tx, d dialect) error {
	table := tableSpec{name: "scan_access_leases", cols: []column{
		{name: "scan_run_id", kind: colText, primary: true},
		{name: "cluster_id", kind: colText}, {name: "actor_id", kind: colText},
		{name: "credential_version", kind: colText}, {name: "coverage", kind: colLong},
		{name: "expires_at", kind: colTime}, {name: "revoked_at", kind: colTimeOrNull},
	}}
	_, err := tx.ExecContext(ctx, d.createTable(table))
	return err
}

func (s *dbStore) CreateScanAccessLease(ctx context.Context, lease ScanAccessLease) error {
	now := time.Now().UTC()
	if lease.ScanRunID == "" || lease.ClusterID == "" || lease.ActorID == "" || lease.CredentialVersion == "" ||
		!json.Valid([]byte(lease.Coverage)) || !lease.ExpiresAt.After(now) {
		return ErrScanLeaseDenied
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO scan_access_leases
		(scan_run_id,cluster_id,actor_id,credential_version,coverage,session_hash,expires_at)
		VALUES(?,?,?,?,?,?,?)`, lease.ScanRunID, lease.ClusterID, lease.ActorID, lease.CredentialVersion, lease.Coverage, lease.SessionHash, lease.ExpiresAt.UTC())
	return err
}

func (s *dbStore) ActiveScanAccessLease(ctx context.Context, runID string) (ScanAccessLease, error) {
	var lease ScanAccessLease
	err := s.db.QueryRowContext(ctx, `SELECT scan_run_id,cluster_id,actor_id,credential_version,coverage,COALESCE(session_hash,''),expires_at
		FROM scan_access_leases WHERE scan_run_id=? AND revoked_at IS NULL AND expires_at>?`, runID, time.Now().UTC()).
		Scan(&lease.ScanRunID, &lease.ClusterID, &lease.ActorID, &lease.CredentialVersion, &lease.Coverage, &lease.SessionHash, &lease.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ScanAccessLease{}, ErrScanLeaseDenied
	}
	return lease, err
}

func (s *dbStore) RevokeScanAccessLease(ctx context.Context, runID string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE scan_access_leases SET revoked_at=? WHERE scan_run_id=? AND revoked_at IS NULL", time.Now().UTC(), runID)
	return err
}
