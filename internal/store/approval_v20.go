package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrApprovalConflict = errors.New("store: approval conflict")

type ApprovalSpec struct {
	SessionID, OriginType, GoalID                                                 string
	GoalVersion                                                                   int64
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
	return s.withApprovalTx(ctx, func(tx *sql.Tx) error {
		return s.createApprovalTx(ctx, tx, spec)
	})
}

func (s *dbStore) createApprovalTx(ctx context.Context, tx *sql.Tx, spec ApprovalSpec) error {
	if spec.Checks == "" {
		spec.Checks = "[]"
	}
	if spec.ApprovalID == "" || (spec.TaskID == "" && spec.SessionID == "") || (spec.TaskID != "" && spec.SessionID != "") || spec.RunID == "" || spec.Proposer == "" ||
		spec.ActorID == "" || spec.SpecDigest == "" || !json.Valid([]byte(spec.Checks)) || len(spec.ExecutionIDs) == 0 {
		return fmt.Errorf("invalid approval spec")
	}
	if spec.TaskID == "" {
		spec.OriginType = "session"
	} else {
		spec.OriginType = "task"
	}
	ids, err := json.Marshal(spec.ExecutionIDs)
	if err != nil {
		return err
	}

	if spec.TaskID != "" {
		if _, err := s.lockEventTask(ctx, tx, spec.TaskID); err != nil {
			return err
		}
	} else {
		owner, err := s.lockPersonalSource(ctx, tx, spec.SessionID)
		if err != nil {
			return err
		}
		if owner != spec.ActorID {
			return ErrApprovalConflict
		}
		var runSession string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(session_id,'') FROM task_runs WHERE run_id=? AND task_id IS NULL", spec.RunID).Scan(&runSession); err != nil {
			return err
		}
		if runSession != spec.SessionID {
			return ErrApprovalConflict
		}
	}

	runQuery := "SELECT COALESCE(task_id,''),COALESCE(session_id,''),COALESCE(goal_id,''),goal_version FROM task_runs WHERE run_id=?"
	if s.dialect.name() == "mysql" {
		runQuery += " FOR UPDATE"
	}
	var runTask, runSession, runGoal string
	var runGoalVersion int64
	if err := tx.QueryRowContext(ctx, runQuery, spec.RunID).Scan(&runTask, &runSession, &runGoal, &runGoalVersion); err != nil {
		return err
	}
	if runTask != spec.TaskID || spec.TaskID == "" && runSession != spec.SessionID {
		return ErrApprovalConflict
	}
	if spec.GoalID != runGoal || spec.GoalVersion != runGoalVersion {
		return ErrGoalVersionConflict
	}
	executionQuery := "SELECT status,spec_digest,COALESCE(task_id,''),COALESCE(session_id,''),COALESCE(run_id,''),actor_id FROM executions WHERE execution_id=?"
	if s.dialect.name() == "mysql" {
		executionQuery += " FOR UPDATE"
	}
	now := executionNow()
	type replacedApproval struct {
		id       string
		revision int64
	}

	replacementQuery := "SELECT approval_id,revision FROM task_approvals WHERE COALESCE(task_id,'')=? AND COALESCE(session_id,'')=? AND run_id=? AND status='pending'"
	replacementArgs := []any{spec.TaskID, spec.SessionID, spec.RunID}
	// Each key in one Secret tool invocation has its own human consent. Those
	// cards coexist; creating the next key must not expire an unanswered key.
	if len(spec.ExecutionIDs) == 1 {
		var tool, call string
		err := tx.QueryRowContext(ctx, "SELECT tool_name,COALESCE(tool_call_id,'') FROM executions WHERE execution_id=?", spec.ExecutionIDs[0]).Scan(&tool, &call)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if index := strings.LastIndex(call, ".secret-read."); tool == "get_secret_value" && index > 0 {
			prefix := call[:index+len(".secret-read.")]
			replacementQuery += " AND NOT EXISTS(SELECT 1 FROM executions e WHERE e.approval_id=task_approvals.approval_id AND e.tool_name='get_secret_value' AND SUBSTR(e.tool_call_id,1,?)=?)"
			replacementArgs = append(replacementArgs, len(prefix), prefix)
		}
	}
	replacementQuery += " ORDER BY approval_id"
	replaced, err := listV21(ctx, tx, func(row scanner) (replacedApproval, error) {
		var approval replacedApproval
		err := row.Scan(&approval.id, &approval.revision)
		return approval, err
	}, replacementQuery, replacementArgs...)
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
		var status, digest, taskID, sessionID, runID, actor string
		err := tx.QueryRowContext(ctx, executionQuery, id).Scan(&status, &digest, &taskID, &sessionID, &runID, &actor)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (status != "pending_approval" || digest != spec.SpecDigest || taskID != spec.TaskID || runID != spec.RunID || actor != spec.ActorID || spec.TaskID == "" && sessionID != spec.SessionID)) {
			return ErrApprovalConflict
		}
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO task_approvals (approval_id,task_id,run_id,proposer,actor_id,execution_ids,spec_digest,risk_summary,checks,session_id,origin_type,goal_id,goal_version,status,expires_at,revision,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,'pending',?,1,?,?)",
		spec.ApprovalID, optionalExecutionText(spec.TaskID), spec.RunID, spec.Proposer, spec.ActorID, string(ids), spec.SpecDigest, spec.RiskSummary, spec.Checks, optionalExecutionText(spec.SessionID), spec.OriginType, optionalExecutionText(spec.GoalID), spec.GoalVersion, now.Add(24*time.Hour), now, now)
	if err != nil {
		return mapErr(err, "create approval")
	}
	for _, approval := range replaced {
		if err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx,
			"UPDATE task_approvals SET status='superseded',revision=revision+1,updated_at=? WHERE approval_id=? AND status='pending' AND revision=?",
			now, approval.id, approval.revision); err != nil {
			return err
		}
		if err := appendApprovalEvent(ctx, tx, spec.TaskID, approval.id, "superseded", approval.revision+1, now); err != nil {
			return err
		}
		if err := wakeApprovalRun(ctx, tx, spec.TaskID, spec.RunID, approval.id, now); err != nil {
			return err
		}
	}
	return appendApprovalEvent(ctx, tx, spec.TaskID, spec.ApprovalID, "pending", 1, now)
}

func (s *dbStore) GetApproval(ctx context.Context, approvalID string) (*TaskApproval, error) {
	var approval TaskApproval
	var ids []byte
	err := s.db.QueryRowContext(ctx, "SELECT approval_id,COALESCE(task_id,''),COALESCE(session_id,''),origin_type,COALESCE(goal_id,''),goal_version,run_id,proposer,actor_id,execution_ids,spec_digest,risk_summary,checks,status,COALESCE(decided_by,''),decided_at,expires_at,revision,created_at,updated_at FROM task_approvals WHERE approval_id=?", approvalID).Scan(
		&approval.ApprovalID, &approval.TaskID, &approval.SessionID, &approval.OriginType, &approval.GoalID, &approval.GoalVersion, &approval.RunID, &approval.Proposer, &approval.ActorID, &ids,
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
	return s.withApprovalEventTx(ctx, approvalID, func(tx *sql.Tx, taskID string) error {
		if taskID == "" {
			var actor, sessionID string
			if err := tx.QueryRowContext(ctx, "SELECT actor_id,session_id FROM task_approvals WHERE approval_id=?", approvalID).Scan(&actor, &sessionID); err != nil {
				return err
			}
			owner, err := s.lockPersonalSource(ctx, tx, sessionID)
			if err != nil {
				return err
			}
			if actor != owner || decidedBy != owner {
				return ErrApprovalConflict
			}
		}
		now := executionNow()
		err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, "UPDATE task_approvals SET status=?,decided_by=?,decided_at=?,revision=revision+1,updated_at=? WHERE approval_id=? AND revision=? AND status='pending'",
			status, optionalExecutionText(decidedBy), now, now, approvalID, expectedRevision)
		if err != nil {
			return err
		}
		return advanceApprovalExecutions(ctx, tx, taskID, approvalID, status, now)
	})
}

func (s *dbStore) ExpireApproval(ctx context.Context, approvalID string) error {
	return s.withApprovalEventTx(ctx, approvalID, func(tx *sql.Tx, taskID string) error {
		now := executionNow()
		err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, "UPDATE task_approvals SET status='expired',revision=revision+1,updated_at=? WHERE approval_id=? AND status='pending' AND expires_at<=?", now, approvalID, now)
		if err != nil {
			return err
		}
		return advanceApprovalExecutions(ctx, tx, taskID, approvalID, "expired", now)
	})
}

func (s *dbStore) withApprovalEventTx(ctx context.Context, approvalID string, fn func(*sql.Tx, string) error) error {
	// Resolve the immutable binding before opening the MySQL snapshot.
	// Every approval writer acquires the task lock before the approval lock.
	var taskID, sessionID, runID string
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(task_id,''),COALESCE(session_id,''),run_id FROM task_approvals WHERE approval_id=?", approvalID).Scan(&taskID, &sessionID, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrApprovalConflict
	}
	if err != nil {
		return err
	}
	return s.withApprovalTx(ctx, func(tx *sql.Tx) error {
		if taskID != "" {
			if _, err := s.lockEventTask(ctx, tx, taskID); err != nil {
				return err
			}
		} else {
			if _, err := s.lockPersonalSource(ctx, tx, sessionID); err != nil {
				return err
			}
		}
		query := "SELECT revision FROM task_runs WHERE run_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, query, runID).Scan(&revision); err != nil {
			return err
		}
		return fn(tx, taskID)
	})
}

func appendApprovalEvent(ctx context.Context, tx *sql.Tx, taskID, approvalID, status string, revision int64, now time.Time) error {
	return appendApprovalOriginEvent(ctx, tx, taskID, approvalID, "approval", approvalID, "approval.updated", revision,
		map[string]any{"approvalId": approvalID, "status": status}, now)
}

func advanceApprovalExecutions(ctx context.Context, tx *sql.Tx, taskID, approvalID, status string, now time.Time) error {
	var rawIDs []byte
	var revision int64
	if err := tx.QueryRowContext(ctx, "SELECT execution_ids,revision FROM task_approvals WHERE approval_id=?", approvalID).Scan(&rawIDs, &revision); err != nil {
		return mapErr(err, "get approval execution IDs")
	}
	var ids []string
	if err := json.Unmarshal(rawIDs, &ids); err != nil {
		return fmt.Errorf("decode approval execution IDs: %w", err)
	}
	if err := appendApprovalEvent(ctx, tx, taskID, approvalID, status, revision, now); err != nil {
		return err
	}
	const query = "UPDATE executions SET status=?,revision=revision+1,updated_at=? WHERE execution_id=? AND status='pending_approval'"
	for _, id := range ids {
		err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, query, status, now, id)
		if status == "expired" && errors.Is(err, ErrApprovalConflict) {
			continue
		}
		if err != nil {
			return err
		}
		var executionRevision int64
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM executions WHERE execution_id=?", id).Scan(&executionRevision); err != nil {
			return err
		}
		if err := appendApprovalOriginEvent(ctx, tx, taskID, approvalID, "execution", id, "execution.updated", executionRevision,
			map[string]any{"executionId": id, "status": status}, now); err != nil {
			return err
		}
	}
	var runID string
	if err := tx.QueryRowContext(ctx, "SELECT run_id FROM task_approvals WHERE approval_id=?", approvalID).Scan(&runID); err != nil {
		return err
	}
	return wakeApprovalRun(ctx, tx, taskID, runID, approvalID, now)
}

func wakeApprovalRun(ctx context.Context, tx *sql.Tx, taskID, runID, approvalID string, now time.Time) error {
	result, err := tx.ExecContext(ctx, "UPDATE task_runs SET status='pending',status_reason=NULL,claimed_by=NULL,lease_until=NULL,revision=revision+1,updated_at=? WHERE run_id=? AND status='waiting' AND (status_reason IS NULL OR status_reason=?)",
		now, runID, "approval:"+approvalID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed > 0 {
		var revision int64
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM task_runs WHERE run_id=?", runID).Scan(&revision); err != nil {
			return err
		}
		if err := insertRuntimeEvent(ctx, tx, taskID, runID, "run.updated", revision, now); err != nil {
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

func appendApprovalOriginEvent(ctx context.Context, tx *sql.Tx, taskID, approvalID, aggregateType, aggregateID, eventType string, revision int64, data map[string]any, now time.Time) error {
	if taskID != "" {
		return appendBusinessEvent(ctx, tx, taskID, aggregateType, aggregateID, eventType, revision, data, now)
	}
	var sessionID string
	if err := tx.QueryRowContext(ctx, "SELECT session_id FROM task_approvals WHERE approval_id=?", approvalID).Scan(&sessionID); err != nil {
		return err
	}
	data["sessionId"] = sessionID
	data["revision"] = revision
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return insertOutboxEvent(ctx, tx, OutboxEvent{EventID: rand.Text(), AggregateType: aggregateType, AggregateID: aggregateID, Revision: revision, Type: eventType, Payload: string(payload), CreatedAt: now, NextAttemptAt: now})
}
