package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var ErrGoalVersionConflict = errors.New("store: goal version conflict")

// GoalHead is the single advanceable head of a goal. Run claims, approvals and
// execution specs bind to one goal_version; revising the head makes older
// bindings stale without mutating their frozen records.
type GoalHead struct {
	GoalID, OriginType, OwnerID, ActiveRunID string
	GoalVersion, Revision, EventWatermark    int64
	NextCheckAt, Deadline                    sql.NullTime
	CreatedAt, UpdatedAt                     time.Time
}

func (s *dbStore) lockGoalHeadTx(ctx context.Context, tx *sql.Tx, goalID string) (*GoalHead, error) {
	query := "SELECT goal_id,origin_type,owner_id,goal_version,revision,COALESCE(active_run_id,''),next_check_at,deadline,event_watermark,created_at,updated_at FROM goal_heads WHERE goal_id=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var head GoalHead
	err := tx.QueryRowContext(ctx, query, goalID).Scan(&head.GoalID, &head.OriginType, &head.OwnerID, &head.GoalVersion, &head.Revision, &head.ActiveRunID, &head.NextCheckAt, &head.Deadline, &head.EventWatermark, &head.CreatedAt, &head.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, mapErr(err, "lock goal head")
	}
	return &head, nil
}

func (s *dbStore) GetGoalHead(ctx context.Context, goalID string) (*GoalHead, error) {
	var head GoalHead
	err := s.db.QueryRowContext(ctx, "SELECT goal_id,origin_type,owner_id,goal_version,revision,COALESCE(active_run_id,''),next_check_at,deadline,event_watermark,created_at,updated_at FROM goal_heads WHERE goal_id=?", goalID).Scan(&head.GoalID, &head.OriginType, &head.OwnerID, &head.GoalVersion, &head.Revision, &head.ActiveRunID, &head.NextCheckAt, &head.Deadline, &head.EventWatermark, &head.CreatedAt, &head.UpdatedAt)
	if err != nil {
		return nil, mapErr(err, "get goal head")
	}
	return &head, nil
}

// ReviseGoalVersion advances the goal version with a compare-and-set. Runs,
// approvals and execution specs bound to the previous version are rejected.
func (s *dbStore) ReviseGoalVersion(ctx context.Context, goalID string, expectedVersion int64) (int64, error) {
	if goalID == "" || expectedVersion <= 0 {
		return 0, ErrGoalVersionConflict
	}
	var next int64
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		head, err := s.lockGoalHeadTx(ctx, tx, goalID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrGoalVersionConflict
			}
			return err
		}
		if head.GoalVersion != expectedVersion {
			return ErrGoalVersionConflict
		}
		next = head.GoalVersion + 1
		return executionAffected(ErrGoalVersionConflict, tx.ExecContext, ctx,
			"UPDATE goal_heads SET goal_version=?,revision=revision+1,updated_at=? WHERE goal_id=? AND revision=?",
			next, executionNow(), goalID, head.Revision)
	})
	return next, err
}

// RunCheckpointInput carries the optional advancement fields accepted by the
// Runtime checkpoint API. Zero values keep legacy checkpoint behavior.
type RunCheckpointInput struct {
	ChatText       *RuntimeChatText
	ChatMessage    *RuntimeChatMessage
	ExpectedCursor int64
	Checkpoint     string
	GoalVersion    int64
	StepChanges    json.RawMessage
	EvidenceRefs   []string
	Verification   json.RawMessage
	WaitReason     string
	NextCheckAt    *time.Time
	Deadline       *time.Time
	BudgetUsed     *int
}

func (s *dbStore) WriteRunCheckpointOptions(ctx context.Context, key ExecutionRequestKey, fence RunFence, input RunCheckpointInput) (*ControlAPIReceipt, error) {
	if input.ExpectedCursor < 0 || !json.Valid([]byte(input.Checkpoint)) || input.GoalVersion < 0 {
		return nil, ErrRunClaimConflict
	}
	if len(input.StepChanges) > 0 && !json.Valid(input.StepChanges) {
		return nil, ErrRunClaimConflict
	}
	if len(input.Verification) > 0 && !json.Valid(input.Verification) {
		return nil, ErrRunClaimConflict
	}
	if input.BudgetUsed != nil && *input.BudgetUsed < 0 {
		return nil, ErrRunClaimConflict
	}
	switch input.WaitReason {
	case "", "approval", "input", "observation":
	default:
		return nil, ErrRunClaimConflict
	}
	now := executionNow()
	if input.NextCheckAt != nil && !input.NextCheckAt.After(now) {
		return nil, ErrRunClaimConflict
	}
	if input.Deadline != nil && !input.Deadline.After(now) {
		return nil, ErrRunClaimConflict
	}
	if input.WaitReason == "observation" && input.NextCheckAt == nil && input.Deadline == nil {
		return nil, ErrRunClaimConflict
	}
	var wait struct{ ApprovalID string }
	if input.WaitReason == "approval" && json.Unmarshal([]byte(input.Checkpoint), &wait) != nil {
		return nil, ErrRunClaimConflict
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ControlAPIReceipt, error) {
		taskID, _, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return nil, err
		}
		if fence.ExpectedRevision != 0 && fence.ExpectedRevision != revision {
			return nil, ErrRunClaimConflict
		}
		var cursor, runGoalVersion int64
		var sessionID, goalID string
		if err := tx.QueryRowContext(ctx, "SELECT checkpoint_cursor,COALESCE(goal_id,''),goal_version,COALESCE(session_id,'') FROM task_runs WHERE run_id=?", fence.RunID).Scan(&cursor, &goalID, &runGoalVersion, &sessionID); err != nil {
			return nil, err
		}
		if cursor != input.ExpectedCursor {
			return nil, ErrRunClaimConflict
		}
		if input.GoalVersion != 0 && (goalID == "" || input.GoalVersion != runGoalVersion) {
			return nil, ErrGoalVersionConflict
		}
		var head *GoalHead
		if goalID != "" {
			head, err = s.lockGoalHeadTx(ctx, tx, goalID)
			if err != nil {
				return nil, err
			}
			if head.GoalVersion != runGoalVersion || (head.ActiveRunID != "" && head.ActiveRunID != fence.RunID) {
				return nil, ErrGoalVersionConflict
			}
		}
		if input.ChatText != nil && input.ChatMessage != nil {
			return nil, ErrRunClaimConflict
		}
		if input.ChatMessage != nil {
			if err := s.checkpointChatMessage(ctx, tx, fence.RunID, sessionID, *input.ChatMessage, now); err != nil {
				return nil, err
			}
		}
		if input.ChatText != nil {
			if err := s.checkpointChatText(ctx, tx, fence.RunID, sessionID, *input.ChatText, now); err != nil {
				return nil, err
			}
		}
		cursor++
		if _, err := tx.ExecContext(ctx, "INSERT INTO run_checkpoints (run_id,`cursor`,checkpoint,created_at) VALUES (?,?,?,?)", fence.RunID, cursor, input.Checkpoint, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM run_checkpoints WHERE run_id=? AND `cursor`<?", fence.RunID, max(int64(0), cursor-4)); err != nil {
			return nil, err
		}
		state := "running"
		var waitingFor string
		if input.WaitReason == "approval" {
			query := "SELECT approval_id FROM task_approvals WHERE run_id=? AND status='pending' AND expires_at>? ORDER BY approval_id LIMIT 1"
			args := []any{fence.RunID, now}
			if wait.ApprovalID != "" {
				query = "SELECT approval_id FROM task_approvals WHERE run_id=? AND expires_at>? AND approval_id=? AND status='pending'"
				args = append(args, wait.ApprovalID)
			}
			if s.dialect.name() == "mysql" {
				query += " FOR UPDATE"
			}
			var pending string
			err := tx.QueryRowContext(ctx, query, args...).Scan(&pending)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err == nil {
				state = "waiting"
				waitingFor = "approval:" + pending
			}
		} else if input.WaitReason == "input" || input.WaitReason == "observation" {
			state = "waiting"
			waitingFor = input.WaitReason
		}
		nextCheck, deadline := input.NextCheckAt, input.Deadline
		if state == "waiting" && input.WaitReason == "approval" {
			nextCheck, deadline = nil, nil
		}
		if state != "waiting" {
			nextCheck, deadline = nil, nil
		}
		nextCheckValue := nullTime(nextCheck)
		deadlineValue := nullTime(deadline)
		if _, err := tx.ExecContext(ctx, "UPDATE task_runs SET checkpoint_cursor=?,status=?,status_reason=?,next_check_at=?,deadline=?,budget_used=COALESCE(?,budget_used),revision=revision+1,updated_at=? WHERE run_id=?",
			cursor, state, optionalExecutionText(waitingFor), nextCheckValue, deadlineValue, nullableInt(input.BudgetUsed), now, fence.RunID); err != nil {
			return nil, err
		}
		if state == "waiting" {
			if _, err := tx.ExecContext(ctx, "UPDATE task_runs SET claimed_by=NULL,lease_until=NULL WHERE run_id=?", fence.RunID); err != nil {
				return nil, err
			}
		}
		goalRevision := revision + 1
		if head != nil {
			goalRevision = head.Revision + 1
			if err := executionAffected(ErrGoalVersionConflict, tx.ExecContext, ctx,
				"UPDATE goal_heads SET next_check_at=?,deadline=?,revision=revision+1,event_watermark=event_watermark+?,updated_at=? WHERE goal_id=? AND revision=?",
				nextCheckValue, deadlineValue, boolInt(len(input.StepChanges) > 0), now, goalID, head.Revision); err != nil {
				return nil, err
			}
		}
		if len(input.StepChanges) > 0 || len(input.Verification) > 0 {
			payload := map[string]any{"runId": fence.RunID, "taskId": taskID, "sessionId": sessionID, "goalId": goalID, "goalVersion": runGoalVersion, "revision": goalRevision}
			if len(input.StepChanges) > 0 {
				payload["stepChanges"] = json.RawMessage(input.StepChanges)
			}
			if len(input.Verification) > 0 {
				payload["verification"] = json.RawMessage(input.Verification)
			}
			if len(input.EvidenceRefs) > 0 {
				payload["evidenceRefs"] = input.EvidenceRefs
			}
			aggregateType, aggregateID := "run", fence.RunID
			if goalID != "" {
				aggregateType, aggregateID = "goal", goalID
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			if err := insertOutboxEvent(ctx, tx, OutboxEvent{EventID: rand.Text(), AggregateType: aggregateType, AggregateID: aggregateID, Revision: goalRevision, Type: "goal.updated", Payload: string(encoded), CreatedAt: now, NextAttemptAt: now}); err != nil {
				return nil, err
			}
		}
		if err := insertRuntimeEvent(ctx, tx, taskID, fence.RunID, "run.updated", revision+1, now); err != nil {
			return nil, err
		}
		return &ControlAPIReceipt{StatusCode: 200, Cursor: cursor, Revision: revision + 1, Status: state}, nil
	})
}

func nullTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}

func nullableInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

// WakeDueRuns moves waiting runs whose observation window or deadline elapsed
// back to pending. The status guard guarantees one claimable transition even
// when several API replicas scan the same due work.
func (s *dbStore) WakeDueRuns(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		limit = 20
	}
	woken := 0
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT run_id,COALESCE(task_id,'') FROM task_runs WHERE status='waiting' AND ((next_check_at IS NOT NULL AND next_check_at<=?) OR (deadline IS NOT NULL AND deadline<=?)) ORDER BY COALESCE(next_check_at,deadline),run_id LIMIT ?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE SKIP LOCKED"
		}
		rows, err := tx.QueryContext(ctx, query, now, now, limit)
		if err != nil {
			return err
		}
		type dueRun struct{ runID, taskID string }
		var due []dueRun
		for rows.Next() {
			var item dueRun
			if err := rows.Scan(&item.runID, &item.taskID); err != nil {
				rows.Close()
				return err
			}
			due = append(due, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, item := range due {
			result, err := tx.ExecContext(ctx, "UPDATE task_runs SET status='pending',claimed_by=NULL,lease_until=NULL,next_check_at=NULL,deadline=NULL,revision=revision+1,updated_at=? WHERE run_id=? AND status='waiting' AND ((next_check_at IS NOT NULL AND next_check_at<=?) OR (deadline IS NOT NULL AND deadline<=?))", now, item.runID, now, now)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed == 0 {
				continue
			}
			var revision int64
			if err := tx.QueryRowContext(ctx, "SELECT revision FROM task_runs WHERE run_id=?", item.runID).Scan(&revision); err != nil {
				return err
			}
			if err := insertRuntimeEvent(ctx, tx, item.taskID, item.runID, "run.updated", revision, now); err != nil {
				return err
			}
			woken++
		}
		return nil
	})
	return woken, err
}

func clearGoalActiveRun(ctx context.Context, tx *sql.Tx, goalID, runID string, now time.Time) error {
	if goalID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, "UPDATE goal_heads SET active_run_id=NULL,revision=revision+1,updated_at=? WHERE goal_id=? AND active_run_id=?", now, goalID, runID)
	return err
}

func validateGoalBinding(goalID string, goalVersion int64, runGoalID string, runGoalVersion int64) error {
	if goalID != runGoalID || goalVersion != runGoalVersion {
		return ErrGoalVersionConflict
	}
	if goalID != "" && goalVersion <= 0 {
		return ErrGoalVersionConflict
	}
	return nil
}
