package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

var ErrPolicyDecisionInvalid = errors.New("store: auto read-only policy decision invalid")

const AutoReadPolicy = "read_only_v1"

// AutoReadDecision is the server-verifiable policy reference stored in place of
// a TaskApproval for provably read-only executions. It binds the decision to
// one execution, actor, tool version, normalized arguments and target.
type AutoReadDecision struct {
	DecisionID, ExecutionID, ActorID, ToolName, ToolVersion string
	ArgumentsDigest, TargetDigest, Policy                   string
	ExpiresAt                                               time.Time
}

// ExecutionFieldDigest is the shared digest for the frozen JSON fields bound by
// an auto read-only policy decision.
func ExecutionFieldDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (s *dbStore) GetAutoReadDecision(ctx context.Context, decisionID string) (*AutoReadDecision, error) {
	var decision AutoReadDecision
	err := s.db.QueryRowContext(ctx, "SELECT decision_id,execution_id,actor_id,tool_name,tool_version,arguments_digest,target_digest,policy,expires_at FROM auto_read_decisions WHERE decision_id=?", decisionID).
		Scan(&decision.DecisionID, &decision.ExecutionID, &decision.ActorID, &decision.ToolName, &decision.ToolVersion, &decision.ArgumentsDigest, &decision.TargetDigest, &decision.Policy, &decision.ExpiresAt)
	if err != nil {
		return nil, mapErr(err, "get auto read decision")
	}
	return &decision, nil
}

// CreateAutoReadExecution atomically records a read-only policy decision and
// its approved execution. It never writes a TaskApproval row.
func (s *dbStore) CreateAutoReadExecution(ctx context.Context, spec ExecutionSpec, decision AutoReadDecision) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		return s.createAutoReadExecutionTx(ctx, tx, spec, decision)
	})
}

func (s *dbStore) createAutoReadExecutionTx(ctx context.Context, tx *sql.Tx, spec ExecutionSpec, decision AutoReadDecision) error {
	if spec.ApprovalKind != "auto_read" || spec.ApprovalID == "" || spec.ApprovalID != decision.DecisionID {
		return ErrPolicyDecisionInvalid
	}
	now := executionNow()
	if decision.ExecutionID != spec.ExecutionID || decision.ActorID != spec.ActorID ||
		decision.ToolName != spec.ToolName || decision.ToolVersion != spec.ToolVersion ||
		decision.ArgumentsDigest != ExecutionFieldDigest(spec.Arguments) ||
		decision.TargetDigest != ExecutionFieldDigest(spec.Target) ||
		decision.Policy != AutoReadPolicy || !decision.ExpiresAt.After(now) || decision.ExpiresAt.After(now.Add(10*time.Minute)) {
		return ErrPolicyDecisionInvalid
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO auto_read_decisions (decision_id,execution_id,actor_id,tool_name,tool_version,arguments_digest,target_digest,policy,expires_at,created_at) VALUES (?,?,?,?,?,?,?,?,?,?)",
		decision.DecisionID, decision.ExecutionID, decision.ActorID, decision.ToolName, decision.ToolVersion, decision.ArgumentsDigest, decision.TargetDigest, decision.Policy, decision.ExpiresAt, now); err != nil {
		return mapErr(err, "create auto read decision")
	}
	return s.createCanonicalExecutionTx(ctx, tx, spec, "approved")
}

func (s *dbStore) createCanonicalExecutionTx(ctx context.Context, tx *sql.Tx, spec ExecutionSpec, status string) error {
	if spec.ExecutionID == "" || (status != "pending_approval" && status != "approved" && status != "inline_approved") ||
		(spec.ExecutorType != "cluster_tool" && spec.ExecutorType != "sandbox" && spec.ExecutorType != "host") ||
		(spec.TaskID != "" && spec.RunID == "") || (spec.TaskID == "" && spec.SessionID == "") {
		return fmt.Errorf("invalid canonical execution")
	}
	if spec.ApprovalKind == "" {
		spec.ApprovalKind = "human"
	}
	if spec.ApprovalKind != "human" && spec.ApprovalKind != "auto_read" {
		return ErrPolicyDecisionInvalid
	}
	expectedOriginType, expectedOriginID := "task", spec.TaskID
	if spec.TaskID == "" {
		expectedOriginType, expectedOriginID = "session", spec.SessionID
	}
	if spec.OriginType == "" {
		spec.OriginType = expectedOriginType
	}
	if spec.OriginID == "" {
		spec.OriginID = expectedOriginID
	}
	if spec.OriginType != expectedOriginType || spec.OriginID != expectedOriginID {
		return ErrPolicyDecisionInvalid
	}
	if spec.RunID != "" {
		query := "SELECT COALESCE(goal_id,''),goal_version,COALESCE(step_id,'') FROM task_runs WHERE run_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var runGoal, runStep string
		var runGoalVersion int64
		err := tx.QueryRowContext(ctx, query, spec.RunID).Scan(&runGoal, &runGoalVersion, &runStep)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := validateGoalBinding(spec.GoalID, spec.GoalVersion, runGoal, runGoalVersion); err != nil {
				return err
			}
			if runGoal != "" {
				head, err := s.lockGoalHeadTx(ctx, tx, runGoal)
				if err != nil {
					return err
				}
				if head.GoalVersion != runGoalVersion {
					return ErrGoalVersionConflict
				}
			}
			if runStep != "" && spec.StepID != runStep {
				return ErrGoalVersionConflict
			}
		} else if spec.GoalID != "" {
			return ErrGoalVersionConflict
		}
	}
	now := executionNow()
	_, err := tx.ExecContext(ctx, `INSERT INTO executions (execution_id,task_id,run_id,tool_call_id,session_id,
 approval_id,actor_id,executor_type,tool_name,tool_version,arguments,target,identity_ref,output_policy,content_refs,
 credential_version,spec_digest,status,origin_type,origin_id,goal_id,goal_version,step_id,approval_kind,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		spec.ExecutionID, optionalExecutionText(spec.TaskID), optionalExecutionText(spec.RunID), optionalExecutionText(spec.ToolCallID), optionalExecutionText(spec.SessionID),
		spec.ApprovalID, spec.ActorID, spec.ExecutorType, spec.ToolName, spec.ToolVersion, spec.Arguments, spec.Target, spec.IdentityRef, spec.OutputPolicy,
		spec.ContentRefs, spec.CredentialVersion, spec.SpecDigest, status, spec.OriginType, spec.OriginID, optionalExecutionText(spec.GoalID), spec.GoalVersion, optionalExecutionText(spec.StepID), spec.ApprovalKind, now, now)
	return mapErr(err, "create canonical execution")
}
