package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrHostConflict = errors.New("store: host conflict")

type HostSpec struct {
	HostID, ClusterID, NodeUID, DisplayName string
	ReceptorNodeID, DeviceCertFingerprint   string
}

type Host struct {
	HostID, NodeUID, DisplayName, ReceptorNodeID, DeviceCertFingerprint string
	ClusterID                                                           sql.NullString
	EnrollStatus, AgentVersion                                          string
	LastHeartbeatAt, LastReceiptAt, RevokedAt                           sql.NullTime
	Revision                                                            int64
	CreatedAt, UpdatedAt                                                time.Time
}

type HostStore interface {
	CreateHost(context.Context, HostSpec) error
	GetHost(context.Context, string) (*Host, error)
	ListHostsByCluster(context.Context, string) ([]Host, error)
	RecordHostHeartbeat(context.Context, string, string, time.Time) error
	RecordHostReceipt(context.Context, string, time.Time) error
	SetHostEnrollStatus(context.Context, string, int64, string) error
	UpdateHostIdentity(context.Context, string, int64, string, string) error
}

var _ HostStore = (*dbStore)(nil)

const hostSelect = "SELECT host_id,cluster_id,node_uid,display_name,receptor_node_id,device_cert_fingerprint,enroll_status,agent_version,last_heartbeat_at,last_receipt_at,revoked_at,revision,created_at,updated_at FROM hosts"

func scanHost(row scanner) (Host, error) {
	var h Host
	err := row.Scan(&h.HostID, &h.ClusterID, &h.NodeUID, &h.DisplayName, &h.ReceptorNodeID, &h.DeviceCertFingerprint,
		&h.EnrollStatus, &h.AgentVersion, &h.LastHeartbeatAt, &h.LastReceiptAt, &h.RevokedAt, &h.Revision, &h.CreatedAt, &h.UpdatedAt)
	return h, err
}

func (s *dbStore) CreateHost(ctx context.Context, spec HostSpec) error {
	if spec.HostID == "" || spec.NodeUID == "" || spec.DisplayName == "" {
		return fmt.Errorf("invalid host")
	}
	now := executionNow()
	_, err := s.db.ExecContext(ctx, "INSERT INTO hosts (host_id,cluster_id,node_uid,display_name,receptor_node_id,device_cert_fingerprint,enroll_status,agent_version,revision,created_at,updated_at) VALUES (?,?,?,?,?,?,'pending','',1,?,?)",
		spec.HostID, optionalExecutionText(spec.ClusterID), spec.NodeUID, spec.DisplayName, spec.ReceptorNodeID, spec.DeviceCertFingerprint, now, now)
	return mapErr(err, "create host")
}

func (s *dbStore) GetHost(ctx context.Context, hostID string) (*Host, error) {
	h, err := scanHost(s.db.QueryRowContext(ctx, hostSelect+" WHERE host_id=?", hostID))
	if err != nil {
		return nil, mapErr(err, "get host")
	}
	return &h, nil
}

func (s *dbStore) ListHostsByCluster(ctx context.Context, clusterID string) ([]Host, error) {
	return listV21(ctx, s.db, scanHost, hostSelect+" WHERE cluster_id=? ORDER BY host_id", clusterID)
}

func (s *dbStore) RecordHostHeartbeat(ctx context.Context, hostID, agentVersion string, at time.Time) error {
	return s.recordHostActivity(ctx, hostID, "UPDATE hosts SET last_heartbeat_at=?,agent_version=?,updated_at=? WHERE host_id=?",
		at.UTC().Truncate(time.Millisecond), agentVersion, executionNow(), hostID)
}

func (s *dbStore) RecordHostReceipt(ctx context.Context, hostID string, at time.Time) error {
	return s.recordHostActivity(ctx, hostID, "UPDATE hosts SET last_receipt_at=?,updated_at=? WHERE host_id=?",
		at.UTC().Truncate(time.Millisecond), executionNow(), hostID)
}

func (s *dbStore) recordHostActivity(ctx context.Context, hostID, query string, args ...any) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		err := executionAffected(ErrNotFound, tx.ExecContext, ctx, query, args...)
		if err == ErrNotFound && s.dialect.name() == "mysql" {
			// MySQL can report zero changed rows for an existing host and an identical update.
			var found string
			err = tx.QueryRowContext(ctx, s.assetForUpdate("SELECT host_id FROM hosts WHERE host_id=?"), hostID).Scan(&found)
		}
		return mapErr(err, "record host activity")
	})
}

func (s *dbStore) SetHostEnrollStatus(ctx context.Context, hostID string, expectedRevision int64, status string) error {
	switch status {
	case "pending", "enrolled", "revoked", "offline_uninstall":
	default:
		return fmt.Errorf("invalid host enrollment status")
	}
	now := executionNow()
	return executionAffected(ErrHostConflict, s.db.ExecContext, ctx,
		"UPDATE hosts SET enroll_status=?,revoked_at=CASE WHEN ?='revoked' THEN ? ELSE revoked_at END,revision=revision+1,updated_at=? WHERE host_id=? AND revision=?",
		status, status, now, now, hostID, expectedRevision)
}

func (s *dbStore) UpdateHostIdentity(ctx context.Context, hostID string, expectedRevision int64, nodeUID, certFingerprint string) error {
	if nodeUID == "" {
		return fmt.Errorf("invalid host node UID")
	}
	err := executionAffected(ErrHostConflict, s.db.ExecContext, ctx,
		"UPDATE hosts SET node_uid=?,device_cert_fingerprint=?,enroll_status='pending',revoked_at=NULL,revision=revision+1,updated_at=? WHERE host_id=? AND revision=?",
		nodeUID, certFingerprint, executionNow(), hostID, expectedRevision)
	return mapErr(err, "update host identity")
}
