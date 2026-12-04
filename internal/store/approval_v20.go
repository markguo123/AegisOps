package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrApprovalConflict = errors.New("store: approval conflict")

type ApprovalSpec struct {
	ApprovalID, TaskID, RunID, Proposer, ActorID, SpecDigest, RiskSummary, Checks string
	ExecutionIDs                                                                  []string
}

type TaskApproval struct {
	ApprovalSpec
	Status, DecidedBy               string
	DecidedAt                       sql.NullTime
	ExpiresAt, CreatedAt, UpdatedAt time.Time
	Revision                        int64
}

type TaskApprovalStore interface {
	CreateApproval(context.Context, ApprovalSpec) error
	GetApproval(context.Context, string) (*TaskApproval, error)
	DecideApproval(context.Context, string, int64, string, string) error
	ExpireApproval(context.Context, string) error
}

var _ TaskApprovalStore = (*dbStore)(nil)

func (s *dbStore) CreateApproval(ctx context.Context, spec ApprovalSpec) error {
	if spec.Checks == "" {
		spec.Checks = "[]"
	}
	if spec.ApprovalID == "" || spec.TaskID == "" || spec.RunID == "" || spec.Proposer == "" ||
		spec.ActorID == "" || spec.SpecDigest == "" || !json.Valid([]byte(spec.Checks)) || len(spec.ExecutionIDs) == 0 {
		return fmt.Errorf("invalid approval spec")
	}
	ids, err := json.Marshal(spec.ExecutionIDs)
	if err != nil {
		return err
	}

	return s.withApprovalTx(ctx, func(tx *sql.Tx) error {
		executionQuery := "SELECT status,spec_digest FROM executions WHERE execution_id=?"
		if s.dialect.name() == "mysql" {
			// Serialize proposals for the same run even when there is no pending approval.
			var runID string
			err := tx.QueryRowContext(ctx, "SELECT run_id FROM task_runs WHERE run_id=? AND task_id=? FOR UPDATE", spec.RunID, spec.TaskID).Scan(&runID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			executionQuery += " FOR UPDATE"
		}
		now := executionNow()
		_, err := tx.ExecContext(ctx, "UPDATE task_approvals SET status='superseded',revision=revision+1,updated_at=? WHERE task_id=? AND run_id=? AND status='pending'", now, spec.TaskID, spec.RunID)
		if err != nil {
			return err
		}
		var existingID string
		err = tx.QueryRowContext(ctx, "SELECT approval_id FROM task_approvals WHERE approval_id=?", spec.ApprovalID).Scan(&existingID)
		if err == nil {
			return ErrExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, id := range spec.ExecutionIDs {
			var status, digest string
			err := tx.QueryRowContext(ctx, executionQuery, id).Scan(&status, &digest)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && (status != "pending_approval" || digest != spec.SpecDigest)) {
				return ErrApprovalConflict
			}
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO task_approvals (approval_id,task_id,run_id,proposer,actor_id,execution_ids,spec_digest,risk_summary,checks,status,expires_at,revision,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,'pending',?,1,?,?)",
			spec.ApprovalID, spec.TaskID, spec.RunID, spec.Proposer, spec.ActorID, string(ids), spec.SpecDigest, spec.RiskSummary, spec.Checks, now.Add(24*time.Hour), now, now)
		return mapErr(err, "create approval")
	})
}

func (s *dbStore) GetApproval(ctx context.Context, approvalID string) (*TaskApproval, error) {
	var approval TaskApproval
	var ids []byte
	err := s.db.QueryRowContext(ctx, "SELECT approval_id,task_id,run_id,proposer,actor_id,execution_ids,spec_digest,risk_summary,checks,status,COALESCE(decided_by,''),decided_at,expires_at,revision,created_at,updated_at FROM task_approvals WHERE approval_id=?", approvalID).Scan(
		&approval.ApprovalID, &approval.TaskID, &approval.RunID, &approval.Proposer, &approval.ActorID, &ids,
		&approval.SpecDigest, &approval.RiskSummary, &approval.Checks, &approval.Status, &approval.DecidedBy,
		&approval.DecidedAt, &approval.ExpiresAt, &approval.Revision, &approval.CreatedAt, &approval.UpdatedAt)
	if err != nil {
		return nil, mapErr(err, "get approval")
	}
	if err := json.Unmarshal(ids, &approval.ExecutionIDs); err != nil {
		return nil, fmt.Errorf("decode approval execution IDs: %w", err)
	}
	return &approval, nil
}

func (s *dbStore) DecideApproval(ctx context.Context, approvalID string, expectedRevision int64, decision, decidedBy string) error {
	var status string
	switch decision {
	case "approve":
		status = "approved"
	case "reject":
		status = "rejected"
	default:
		return fmt.Errorf("invalid approval decision %q", decision)
	}
	return s.withApprovalTx(ctx, func(tx *sql.Tx) error {
		now := executionNow()
		err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, "UPDATE task_approvals SET status=?,decided_by=?,decided_at=?,revision=revision+1,updated_at=? WHERE approval_id=? AND revision=? AND status='pending'",
			status, optionalExecutionText(decidedBy), now, now, approvalID, expectedRevision)
		if err != nil {
			return err
		}
		return advanceApprovalExecutions(ctx, tx, approvalID, status, now)
	})
}

func (s *dbStore) ExpireApproval(ctx context.Context, approvalID string) error {
	return s.withApprovalTx(ctx, func(tx *sql.Tx) error {
		now := executionNow()
		err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, "UPDATE task_approvals SET status='expired',revision=revision+1,updated_at=? WHERE approval_id=? AND status='pending' AND expires_at<=?", now, approvalID, now)
		if err != nil {
			return err
		}
		return advanceApprovalExecutions(ctx, tx, approvalID, "expired", now)
	})
}

func advanceApprovalExecutions(ctx context.Context, tx *sql.Tx, approvalID, status string, now time.Time) error {
	var rawIDs []byte
	if err := tx.QueryRowContext(ctx, "SELECT execution_ids FROM task_approvals WHERE approval_id=?", approvalID).Scan(&rawIDs); err != nil {
		return mapErr(err, "get approval execution IDs")
	}
	var ids []string
	if err := json.Unmarshal(rawIDs, &ids); err != nil {
		return fmt.Errorf("decode approval execution IDs: %w", err)
	}
	const query = "UPDATE executions SET status=?,revision=revision+1,updated_at=? WHERE execution_id=? AND status='pending_approval'"
	for _, id := range ids {
		if status == "expired" {
			if _, err := tx.ExecContext(ctx, query, status, now, id); err != nil {
				return err
			}
		} else if err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, query, status, now, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *dbStore) withApprovalTx(ctx context.Context, fn func(*sql.Tx) error) error {
	err := s.withChatTx(ctx, fn)
	if s.mapRunConflict(err) == ErrRunClaimConflict {
		return ErrApprovalConflict
	}
	return err
}
