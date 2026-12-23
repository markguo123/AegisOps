package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var ErrWorkloadIdentityConflict = errors.New("store: workload identity conflict")

var workloadIdentityTables = []tableSpec{
	{name: "workload_enrollments", primaryKey: []string{"enrollment_id"}, cols: []column{
		{name: "enrollment_id", kind: colText}, {name: "principal", kind: colLong}, {name: "bootstrap_hash", kind: colText, unique: true},
		{name: "bootstrap_expires_at", kind: colTime}, {name: "consumed_at", kind: colTimeOrNull}, {name: "revoked_at", kind: colTimeOrNull},
		{name: "revision", kind: colInt, def: "1"}, {name: "created_at", kind: colTime}, {name: "updated_at", kind: colTime},
	}},
	{name: "workload_certificates", primaryKey: []string{"fingerprint"}, cols: []column{
		{name: "fingerprint", kind: colText}, {name: "enrollment_id", kind: colText}, {name: "expires_at", kind: colTime}, {name: "created_at", kind: colTime},
	}},
}

func migrateWorkloadIdentity(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, table := range workloadIdentityTables {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, d.createIndex("idx_workload_cert_enrollment", "workload_certificates", "enrollment_id"))
	if err != nil && !d.isDuplicateIndexErr(err) {
		return err
	}
	return nil
}

type WorkloadEnrollment struct {
	ID, Principal, BootstrapHash string
	BootstrapExpiresAt           time.Time
	ConsumedAt, RevokedAt        sql.NullTime
	Revision                     int64
}
type WorkloadCertificate struct {
	Fingerprint, EnrollmentID string
	ExpiresAt                 time.Time
}
type WorkloadIdentityStore interface {
	GetWorkloadCertificate(context.Context, string) (*WorkloadCertificate, error)
	ReadExecutionRequest(context.Context, ExecutionRequestKey) (*ControlAPIReceipt, error)
	RegisterWorkloadCertificateRequest(context.Context, ExecutionRequestKey, WorkloadCertificate, string, string, string) (*ControlAPIReceipt, error)
	CreateWorkloadEnrollment(context.Context, WorkloadEnrollment) error
	GetWorkloadEnrollment(context.Context, string) (*WorkloadEnrollment, error)
	RegisterWorkloadCertificate(context.Context, WorkloadCertificate, string, string) error
	WorkloadCertificateActive(context.Context, string) (bool, error)
	RevokeWorkloadEnrollment(context.Context, string) error
}

func (s *dbStore) GetWorkloadCertificate(ctx context.Context, fingerprint string) (*WorkloadCertificate, error) {
	var cert WorkloadCertificate
	err := s.db.QueryRowContext(ctx, "SELECT fingerprint,enrollment_id,expires_at FROM workload_certificates WHERE fingerprint=?", fingerprint).Scan(&cert.Fingerprint, &cert.EnrollmentID, &cert.ExpiresAt)
	if err != nil {
		return nil, mapErr(err, "get workload certificate")
	}
	return &cert, nil
}

func (s *dbStore) RegisterWorkloadCertificateRequest(ctx context.Context, key ExecutionRequestKey, cert WorkloadCertificate, bootstrapHash, renewFingerprint, certificatePEM string) (*ControlAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		if err := s.registerWorkloadCertificateTx(ctx, tx, cert, bootstrapHash, renewFingerprint); err != nil {
			return nil, err
		}
		return &ControlAPIReceipt{StatusCode: 201, CertificatePEM: certificatePEM}, nil
	})
}

var _ WorkloadIdentityStore = (*dbStore)(nil)

func (s *dbStore) CreateWorkloadEnrollment(ctx context.Context, e WorkloadEnrollment) error {
	now := executionNow()
	if e.ID == "" || e.Principal == "" || len(e.BootstrapHash) != 64 || !e.BootstrapExpiresAt.After(now) {
		return ErrWorkloadIdentityConflict
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO workload_enrollments (enrollment_id,principal,bootstrap_hash,bootstrap_expires_at,created_at,updated_at) VALUES (?,?,?,?,?,?)", e.ID, e.Principal, e.BootstrapHash, e.BootstrapExpiresAt.UTC(), now, now)
	return mapErr(err, "create workload enrollment")
}

const workloadEnrollmentSelect = "SELECT enrollment_id,principal,bootstrap_hash,bootstrap_expires_at,consumed_at,revoked_at,revision FROM workload_enrollments WHERE enrollment_id=?"

func scanWorkloadEnrollment(row scanner) (*WorkloadEnrollment, error) {
	var e WorkloadEnrollment
	err := row.Scan(&e.ID, &e.Principal, &e.BootstrapHash, &e.BootstrapExpiresAt, &e.ConsumedAt, &e.RevokedAt, &e.Revision)
	return &e, mapErr(err, "get workload enrollment")
}
func (s *dbStore) GetWorkloadEnrollment(ctx context.Context, id string) (*WorkloadEnrollment, error) {
	return scanWorkloadEnrollment(s.db.QueryRowContext(ctx, workloadEnrollmentSelect, id))
}

// Registration consumes bootstrap once or verifies an existing live certificate
// under the enrollment lock. Revocation and renewal therefore serialize.
func (s *dbStore) RegisterWorkloadCertificate(ctx context.Context, cert WorkloadCertificate, bootstrapHash, renewFingerprint string) error {
	if cert.EnrollmentID == "" || len(cert.Fingerprint) != 64 || (bootstrapHash == "") == (renewFingerprint == "") {
		return ErrWorkloadIdentityConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		return s.registerWorkloadCertificateTx(ctx, tx, cert, bootstrapHash, renewFingerprint)
	})
}
func (s *dbStore) registerWorkloadCertificateTx(ctx context.Context, tx *sql.Tx, cert WorkloadCertificate, bootstrapHash, renewFingerprint string) error {
	if cert.EnrollmentID == "" || len(cert.Fingerprint) != 64 || (bootstrapHash == "") == (renewFingerprint == "") {
		return ErrWorkloadIdentityConflict
	}
	query := workloadEnrollmentSelect
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	e, err := scanWorkloadEnrollment(tx.QueryRowContext(ctx, query, cert.EnrollmentID))
	if err != nil {
		return err
	}
	now := executionNow()
	if e.RevokedAt.Valid || !cert.ExpiresAt.After(now) || cert.ExpiresAt.After(now.Add(24*time.Hour)) {
		return ErrWorkloadIdentityConflict
	}
	if bootstrapHash != "" {
		if e.ConsumedAt.Valid || e.BootstrapHash != bootstrapHash || !e.BootstrapExpiresAt.After(now) {
			return ErrWorkloadIdentityConflict
		}
	} else {
		var owner string
		var expiry time.Time
		err := tx.QueryRowContext(ctx, "SELECT enrollment_id,expires_at FROM workload_certificates WHERE fingerprint=?", renewFingerprint).Scan(&owner, &expiry)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrWorkloadIdentityConflict
		}
		if err != nil {
			return err
		}
		if !e.ConsumedAt.Valid || owner != e.ID || !expiry.After(now) {
			return ErrWorkloadIdentityConflict
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO workload_certificates (fingerprint,enrollment_id,expires_at,created_at) VALUES (?,?,?,?)", cert.Fingerprint, e.ID, cert.ExpiresAt.UTC(), now)
	if err != nil {
		return mapErr(err, "register workload certificate")
	}
	if bootstrapHash != "" {
		_, err = tx.ExecContext(ctx, "UPDATE workload_enrollments SET consumed_at=?,revision=revision+1,updated_at=? WHERE enrollment_id=?", now, now, e.ID)
	}
	return err
}
func (s *dbStore) WorkloadCertificateActive(ctx context.Context, fingerprint string) (bool, error) {
	var expiry time.Time
	err := s.db.QueryRowContext(ctx, "SELECT c.expires_at FROM workload_certificates c JOIN workload_enrollments e ON e.enrollment_id=c.enrollment_id WHERE c.fingerprint=? AND e.revoked_at IS NULL AND e.consumed_at IS NOT NULL", fingerprint).Scan(&expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return expiry.After(executionNow()), nil
}
func (s *dbStore) RevokeWorkloadEnrollment(ctx context.Context, id string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := workloadEnrollmentSelect
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		e, err := scanWorkloadEnrollment(tx.QueryRowContext(ctx, query, id))
		if err != nil {
			return err
		}
		if e.RevokedAt.Valid {
			return nil
		}
		now := executionNow()
		if _, err := tx.ExecContext(ctx, "UPDATE workload_enrollments SET revoked_at=?,revision=revision+1,updated_at=? WHERE enrollment_id=?", now, now, id); err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"enrollmentId": id, "principal": e.Principal, "revision": e.Revision + 1})
		if err != nil {
			return err
		}
		return insertOutboxEvent(ctx, tx, OutboxEvent{EventID: rand.Text(), AggregateType: "workload", AggregateID: id, Revision: e.Revision + 1, Type: "workload.revoked", Payload: string(payload), CreatedAt: now, NextAttemptAt: now})
	})
}
