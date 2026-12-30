package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"time"
)

type RunExecutionProposal struct {
	ExecutionID string `json:"executionId"`
	Status      string `json:"status"`
	SpecDigest  string `json:"specDigest"`
	ApprovalID  string `json:"approvalId,omitempty"`
}

// ProposeRunAutoRead commits one API-authorized proposal under the current
// run fence. A repeated tool call must match the original frozen execution.
func (s *dbStore) ProposeRunAutoRead(ctx context.Context, key ExecutionRequestKey, fence RunFence, spec ExecutionSpec, decision AutoReadDecision) (*ControlAPIReceipt, error) {
	return s.proposeRunExecution(ctx, key, fence, spec, "approved", func(tx *sql.Tx) error {
		return s.createAutoReadExecutionTx(ctx, tx, spec, decision)
	})
}

// ProposeRunHumanWrite records a frozen execution and its approval together.
// The API must authorize and prepare the execution before calling this method.
func (s *dbStore) ProposeRunHumanWrite(ctx context.Context, key ExecutionRequestKey, fence RunFence, spec ExecutionSpec, riskSummary, checks string) (*ControlAPIReceipt, error) {
	if spec.ApprovalKind != "human" || spec.ApprovalID == "" || spec.SpecDigest == "" {
		return nil, ErrApprovalConflict
	}
	return s.proposeRunExecution(ctx, key, fence, spec, "pending_approval", func(tx *sql.Tx) error {
		if spec.ToolName == "kubectl" && spec.ToolVersion == "4" || spec.ToolName == "create_resource" && spec.ToolVersion == "1" {
			if err := s.bindOperationSourceTx(ctx, tx, spec); err != nil {
				return err
			}
		}
		if spec.ToolName == "kubectl" && spec.ToolVersion == "2" {
			if err := s.bindGatewayObservationTx(ctx, tx, spec); err != nil {
				return err
			}
		}
		if err := s.createCanonicalExecutionTx(ctx, tx, spec, "pending_approval"); err != nil {
			return err
		}
		if err := s.createApprovalTx(ctx, tx, ApprovalSpec{
			ApprovalID: spec.ApprovalID, SessionID: spec.SessionID, RunID: spec.RunID,
			Proposer: key.Principal, ActorID: spec.ActorID, SpecDigest: spec.SpecDigest,
			GoalID: spec.GoalID, GoalVersion: spec.GoalVersion, ExecutionIDs: []string{spec.ExecutionID},
			RiskSummary: riskSummary, Checks: checks,
		}); err != nil {
			return err
		}
		var turnID string
		var expiry time.Time
		if err := tx.QueryRowContext(ctx, "SELECT r.turn_id,a.expires_at FROM task_runs r JOIN task_approvals a ON a.run_id=r.run_id WHERE a.approval_id=?", spec.ApprovalID).Scan(&turnID, &expiry); err != nil {
			return err
		}
		card := &sse.Interaction{InteractionID: spec.ApprovalID, TurnID: turnID, ToolCallID: spec.ToolCallID,
			Kind: sse.InteractionApproval, Status: sse.InteractionPending, Title: "确认执行变更", Tool: spec.ToolName,
			Summary: runtimeChatTextRedactor.Redact(riskSummary), ExpiresAt: &expiry,
			Options: []sse.ChoiceOption{{Label: "确认执行", Value: "yes"}, {Label: "拒绝", Value: "no"}}}
		return s.projectRunApproval(ctx, tx, spec.SessionID, card)
	})
}

func (s *dbStore) projectRunApproval(ctx context.Context, tx *sql.Tx, sessionID string, card *sse.Interaction) error {
	head, _, err := lockChatHead(ctx, tx, s.dialect, sessionID)
	if err != nil {
		return err
	}
	if card.ItemOrder == 0 {
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(item_order),0)+1 FROM chat_items WHERE session_id=?", sessionID).Scan(&card.ItemOrder); err != nil {
			return err
		}
	}
	now := executionNow()
	event := sse.NewEvent(sessionID, card.TurnID, sse.EventInteractionUpdated, sse.InteractionUpdatedData{Interaction: card})
	_, revisions, err := appendChatEvents(ctx, tx, sessionID, head, []sse.Event{event}, now)
	if err != nil {
		return err
	}
	if err := upsertChatObjects(ctx, tx, s.dialect, ChatCommit{SessionID: sessionID, Interactions: []*sse.Interaction{card}}, revisions, head, now); err != nil {
		return err
	}
	return advanceChatHead(ctx, tx, sessionID, head+1, now)
}

func (s *dbStore) DecideRunApproval(ctx context.Context, sessionID, actorID, approvalID, choice string, revision uint64) error {
	if revision == 0 || (choice != "yes" && choice != "no") {
		return ErrApprovalConflict
	}
	return s.withApprovalEventTx(ctx, approvalID, func(tx *sql.Tx, taskID string) error {
		if taskID != "" {
			return ErrApprovalConflict
		}
		var raw []byte
		var approvalRevision int64
		err := tx.QueryRowContext(ctx, `SELECT i.payload,a.revision FROM task_approvals a JOIN chat_items i
			ON i.session_id=a.session_id AND i.item_id=a.approval_id JOIN task_runs r ON r.run_id=a.run_id
			JOIN sessions s ON s.id=a.session_id WHERE a.approval_id=? AND a.session_id=? AND s.user_id=?
			AND a.actor_id=? AND a.status='pending' AND a.expires_at>? AND r.status IN ('claimed','running','waiting')`,
			approvalID, sessionID, actorID, actorID, executionNow()).Scan(&raw, &approvalRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrApprovalConflict
		}
		if err != nil {
			return err
		}
		var card sse.Interaction
		if json.Unmarshal(raw, &card) != nil || card.Revision != revision || card.Kind != sse.InteractionApproval || card.Status != sse.InteractionPending {
			return ErrApprovalConflict
		}
		card.Status = sse.InteractionRejected
		if choice == "yes" {
			card.Status = sse.InteractionApproved
		}
		now := executionNow()
		if err := executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, `UPDATE task_approvals SET status=?,decided_by=?,decided_at=?,revision=revision+1,updated_at=? WHERE approval_id=? AND revision=? AND status='pending' AND expires_at>?`,
			string(card.Status), actorID, now, now, approvalID, approvalRevision, now); err != nil {
			return err
		}
		if err := advanceApprovalExecutions(ctx, tx, taskID, approvalID, string(card.Status), now); err != nil {
			return err
		}
		return s.projectRunApproval(ctx, tx, sessionID, &card)
	})
}

func (s *dbStore) proposeRunExecution(ctx context.Context, key ExecutionRequestKey, fence RunFence, spec ExecutionSpec, initialStatus string, create func(*sql.Tx) error) (*ControlAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		if spec.ApprovalKind == "human" {
			owner, err := s.lockPersonalSource(ctx, tx, spec.SessionID)
			if err != nil {
				return nil, err
			}
			if owner != spec.ActorID {
				return nil, ErrRunClaimConflict
			}
		}
		taskID, status, _, _, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return nil, err
		}
		if status == "waiting" || taskID != "" || spec.TaskID != "" || spec.RunID != fence.RunID {
			return nil, ErrRunClaimConflict
		}
		var sessID, actorID string
		if err := tx.QueryRowContext(ctx, `SELECT r.session_id,s.user_id FROM task_runs r JOIN sessions s ON r.session_id=s.id
			WHERE r.run_id=? AND r.turn_id IS NOT NULL`, fence.RunID).Scan(&sessID, &actorID); err != nil {
			return nil, mapErr(err, "read run proposal owner")
		}
		if spec.SessionID != sessID || spec.ActorID != actorID {
			return nil, ErrRunClaimConflict
		}
		var proposal RunExecutionProposal
		err = tx.QueryRowContext(ctx, `SELECT execution_id,status,spec_digest,
			CASE WHEN approval_kind='human' THEN COALESCE(approval_id,'') ELSE '' END FROM executions
			WHERE run_id=? AND session_id=? AND tool_call_id=?`, fence.RunID, spec.SessionID, spec.ToolCallID).
			Scan(&proposal.ExecutionID, &proposal.Status, &proposal.SpecDigest, &proposal.ApprovalID)
		if err == nil {
			if proposal.ExecutionID != spec.ExecutionID || proposal.SpecDigest != spec.SpecDigest {
				return nil, ErrRunClaimConflict
			}
			return &ControlAPIReceipt{StatusCode: 200, Proposal: &proposal}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err := create(tx); err != nil {
			return nil, err
		}
		proposal = RunExecutionProposal{ExecutionID: spec.ExecutionID, Status: initialStatus, SpecDigest: spec.SpecDigest}
		if spec.ApprovalKind == "human" {
			proposal.ApprovalID = spec.ApprovalID
		}
		return &ControlAPIReceipt{StatusCode: 200, Proposal: &proposal}, nil
	})
}
