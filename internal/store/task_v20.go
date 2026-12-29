package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrActiveRunConflict = errors.New("store: active run conflict")
var ErrRunClaimConflict = errors.New("store: run claim conflict")

type TaskTarget struct{ TargetType, TargetID, Namespace string }
type TaskSpec struct {
	TaskID, Title, Goal, OwnerID, Status, WaitReason, SourceType, SourceRef string
	CompletionCriteria, Scope                                               string
	Targets                                                                 []TaskTarget
}
type Task struct {
	TaskSpec
	ActiveRunID, LatestReviewID string
	Revision                    int64
	CreatedAt, UpdatedAt        time.Time
}
type RunSpec struct {
	RunID, TaskID, SessionID, TurnID, Status, Input, ModelID, Skills string
	GoalID                                                           string
	GoalVersion                                                      int64
	StepID                                                           string
}
type RunFence struct {
	RunID, WorkerID  string
	Generation       int64
	ExpectedRevision int64
}
type RunClaim struct {
	RunSpec
	Fence          RunFence
	LeaseUntil     time.Time
	Revision       int64
	BudgetUsed     int64
	RecoveryReason string
}
type TaskRunStore interface {
	CreateTask(context.Context, TaskSpec) error
	GetTask(context.Context, string) (*Task, error)
	SetActiveRun(context.Context, string, string, int64) error
	ClearActiveRun(context.Context, string, string) error
	CreateRun(context.Context, RunSpec) error
	ClaimRun(context.Context, string, time.Duration) (*RunClaim, error)
	RenewRun(context.Context, RunFence, time.Duration) (time.Time, error)
	StartRun(context.Context, RunFence) error
	FinishRun(context.Context, RunFence, string, string, string) error
	AppendCheckpoint(context.Context, string, int64, string) error
}

var _ TaskRunStore = (*dbStore)(nil)

func (s *dbStore) CreateTask(ctx context.Context, spec TaskSpec) error {
	switch spec.Status {
	case "pending", "running", "waiting", "canceling", "verified", "partial", "failed", "canceled":
	default:
		return fmt.Errorf("invalid task status %q", spec.Status)
	}
	if spec.TaskID == "" || spec.OwnerID == "" || !json.Valid([]byte(spec.CompletionCriteria)) || !json.Valid([]byte(spec.Scope)) {
		return fmt.Errorf("invalid task ID, owner or JSON")
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		now := executionNow()
		_, err := tx.ExecContext(ctx, "INSERT INTO tasks (task_id,title,goal,owner_id,status,wait_reason,source_type,source_ref,completion_criteria,scope,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)", spec.TaskID, spec.Title, spec.Goal, spec.OwnerID, spec.Status, spec.WaitReason, spec.SourceType, spec.SourceRef, spec.CompletionCriteria, spec.Scope, now, now)
		if err != nil {
			return mapErr(err, "create task")
		}
		for _, target := range spec.Targets {
			if (target.TargetType != "cluster" && target.TargetType != "host") || target.TargetID == "" {
				return fmt.Errorf("invalid task target")
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO task_targets (task_id,target_type,target_id,namespace,created_at) VALUES (?,?,?,?,?)", spec.TaskID, target.TargetType, target.TargetID, optionalExecutionText(target.Namespace), now)
			if err != nil {
				return mapErr(err, "create task target")
			}
		}
		return nil
	})
}

func (s *dbStore) GetTask(ctx context.Context, taskID string) (*Task, error) {
	var task Task
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT task_id,title,goal,owner_id,status,wait_reason,source_type,source_ref,completion_criteria,scope,COALESCE(active_run_id,''),COALESCE(latest_review_id,''),revision,created_at,updated_at FROM tasks WHERE task_id=?", taskID).Scan(&task.TaskID, &task.Title, &task.Goal, &task.OwnerID, &task.Status, &task.WaitReason, &task.SourceType, &task.SourceRef, &task.CompletionCriteria, &task.Scope, &task.ActiveRunID, &task.LatestReviewID, &task.Revision, &task.CreatedAt, &task.UpdatedAt)
		if err != nil {
			return mapErr(err, "get task")
		}
		rows, err := tx.QueryContext(ctx, "SELECT target_type,target_id,COALESCE(namespace,'') FROM task_targets WHERE task_id=? ORDER BY target_type,target_id", taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var target TaskTarget
			if err := rows.Scan(&target.TargetType, &target.TargetID, &target.Namespace); err != nil {
				return err
			}
			task.Targets = append(task.Targets, target)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &task, nil
}

func (s *dbStore) SetActiveRun(ctx context.Context, taskID, runID string, expectedRevision int64) error {
	if runID == "" {
		return fmt.Errorf("invalid run ID")
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		return executionAffected(ErrActiveRunConflict, tx.ExecContext, ctx, "UPDATE tasks SET active_run_id=?,revision=revision+1,updated_at=? WHERE task_id=? AND revision=? AND (active_run_id IS NULL OR active_run_id=?)", runID, executionNow(), taskID, expectedRevision, runID)
	})
}

func (s *dbStore) ClearActiveRun(ctx context.Context, taskID, runID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error { return clearActiveRun(ctx, tx, taskID, runID, executionNow()) })
}

func clearActiveRun(ctx context.Context, tx *sql.Tx, taskID, runID string, now time.Time) error {
	if taskID == "" {
		return nil
	}
	return executionAffected(ErrActiveRunConflict, tx.ExecContext, ctx, "UPDATE tasks SET active_run_id=NULL,revision=revision+1,updated_at=? WHERE task_id=? AND active_run_id=?", now, taskID, runID)
}

func (s *dbStore) CreateRun(ctx context.Context, spec RunSpec) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error { return s.createRunTx(ctx, tx, spec) })
}

func (s *dbStore) createRunTx(ctx context.Context, tx *sql.Tx, spec RunSpec) error {
	switch spec.Status {
	case "pending", "claimed", "running", "waiting", "succeeded", "failed", "canceled":
	default:
		return fmt.Errorf("invalid run status %q", spec.Status)
	}
	if spec.RunID == "" || (spec.TaskID == "" && spec.SessionID == "") || !json.Valid([]byte(spec.Input)) || !json.Valid([]byte(spec.Skills)) {
		return fmt.Errorf("invalid run ID, task ID or JSON")
	}
	if spec.GoalVersion < 0 || (spec.GoalID == "" && spec.GoalVersion != 0) || (spec.GoalID != "" && spec.GoalVersion <= 0) {
		return fmt.Errorf("invalid run goal binding")
	}
	now := executionNow()
	owner, originType := "", "task"
	if spec.TaskID == "" {
		originType = "session"
		actor, err := s.lockPersonalSource(ctx, tx, spec.SessionID)
		if err != nil {
			return err
		}
		owner = actor
		var active int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_runs WHERE task_id IS NULL AND session_id=? AND status NOT IN ('succeeded','failed','canceled')", spec.SessionID).Scan(&active); err != nil {
			return err
		}
		if active != 0 {
			return ErrActiveRunConflict
		}
	} else if spec.GoalID != "" {
		query := "SELECT owner_id FROM tasks WHERE task_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, query, spec.TaskID).Scan(&owner); err != nil {
			return mapErr(err, "lock run task")
		}
	}
	if spec.GoalID != "" {
		if err := s.bindGoalHeadTx(ctx, tx, spec, originType, owner, now); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO task_runs (run_id,task_id,session_id,turn_id,status,input,model_id,skills,goal_id,goal_version,step_id,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)", spec.RunID, optionalExecutionText(spec.TaskID), optionalExecutionText(spec.SessionID), optionalExecutionText(spec.TurnID), spec.Status, spec.Input, spec.ModelID, spec.Skills, optionalExecutionText(spec.GoalID), spec.GoalVersion, optionalExecutionText(spec.StepID), now, now)
	if err != nil {
		return mapErr(err, "create run")
	}
	return nil
}

func (s *dbStore) bindGoalHeadTx(ctx context.Context, tx *sql.Tx, spec RunSpec, originType, owner string, now time.Time) error {
	head, err := s.lockGoalHeadTx(ctx, tx, spec.GoalID)
	if errors.Is(err, ErrNotFound) {
		_, err = tx.ExecContext(ctx, "INSERT INTO goal_heads (goal_id,origin_type,owner_id,goal_version,revision,active_run_id,created_at,updated_at) VALUES (?,?,?,?,1,?,?,?)",
			spec.GoalID, originType, owner, spec.GoalVersion, spec.RunID, now, now)
		return mapErr(err, "create goal head")
	}
	if err != nil {
		return err
	}
	if head.OriginType != originType || head.OwnerID != owner {
		return ErrRunClaimConflict
	}
	if head.GoalVersion != spec.GoalVersion {
		return ErrGoalVersionConflict
	}
	if head.ActiveRunID != "" && head.ActiveRunID != spec.RunID {
		return ErrActiveRunConflict
	}
	return executionAffected(ErrGoalVersionConflict, tx.ExecContext, ctx, "UPDATE goal_heads SET active_run_id=?,revision=revision+1,updated_at=? WHERE goal_id=? AND revision=?", spec.RunID, now, spec.GoalID, head.Revision)
}

const runClaimPredicate = "(status='pending' OR (status IN ('claimed','running') AND lease_until<=?))"

func (s *dbStore) ClaimRun(ctx context.Context, workerID string, lease time.Duration) (*RunClaim, error) {
	if workerID == "" || lease < time.Millisecond {
		return nil, fmt.Errorf("invalid run claim")
	}
	var claim *RunClaim
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		claim, err = s.claimRunTx(ctx, tx, workerID, lease, "agent.v1")
		return err
	})
	if err != nil {
		return nil, s.mapRunConflict(err)
	}
	return claim, nil
}

func (s *dbStore) claimRunTx(ctx context.Context, tx *sql.Tx, workerID string, lease time.Duration, capability string) (*RunClaim, error) {
	now := executionNow()
	query := "SELECT run_id,COALESCE(task_id,''),COALESCE(session_id,''),COALESCE(turn_id,''),input,model_id,skills,claim_generation,revision,status,COALESCE(goal_id,''),goal_version,COALESCE(step_id,''),budget_used FROM task_runs WHERE " + runClaimPredicate
	if capability == "agent.chat.v1" || capability == "agent.chat.skills.v1" {
		query += " AND task_id IS NULL AND turn_id IS NOT NULL AND goal_id IS NULL AND EXISTS (SELECT 1 FROM sessions WHERE id=task_runs.session_id AND mode IN ('general','cluster'))"
		if capability == "agent.chat.v1" {
			query += " AND skills='[]'"
		}
	}
	if capability == "agent.v1" {
		query += " AND (task_id IS NOT NULL OR turn_id IS NULL OR skills='[]')"
	}
	if capability == "agent.general.v1" {
		query += " AND task_id IS NULL AND turn_id IS NOT NULL AND skills='[]' AND EXISTS (SELECT 1 FROM sessions WHERE id=task_runs.session_id AND mode='general')"
	}
	query += " ORDER BY created_at,run_id LIMIT 1"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE SKIP LOCKED"
	}
	candidate := RunClaim{LeaseUntil: now.Add(lease).Truncate(time.Millisecond)}
	spec := &candidate.RunSpec
	var priorStatus string
	err := tx.QueryRowContext(ctx, query, now).Scan(&spec.RunID, &spec.TaskID, &spec.SessionID, &spec.TurnID, &spec.Input, &spec.ModelID, &spec.Skills, &candidate.Fence.Generation, &candidate.Revision, &priorStatus, &spec.GoalID, &spec.GoalVersion, &spec.StepID, &candidate.BudgetUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if priorStatus != "pending" {
		candidate.RecoveryReason = "lease_expired"
	}
	if err := executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, "UPDATE task_runs SET status='claimed',claimed_by=?,lease_until=?,claim_generation=claim_generation+1,revision=revision+1,updated_at=? WHERE run_id=? AND claim_generation=? AND revision=? AND "+runClaimPredicate, workerID, candidate.LeaseUntil, now, spec.RunID, candidate.Fence.Generation, candidate.Revision, now); err != nil {
		return nil, err
	}
	spec.Status = "claimed"
	candidate.Fence = RunFence{RunID: spec.RunID, WorkerID: workerID, Generation: candidate.Fence.Generation + 1}
	candidate.Revision++
	return &candidate, nil
}

func (s *dbStore) mapRunConflict(err error) error {
	var sqliteErr interface{ Code() int }
	if s.dialect.name() == "sqlite" && errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case 5, 6:
			return ErrRunClaimConflict
		}
	}
	return err
}

func (s *dbStore) lockRun(ctx context.Context, tx *sql.Tx, fence RunFence) (string, string, int64, time.Time, error) {
	query := "SELECT COALESCE(task_id,''),status,revision,lease_until FROM task_runs WHERE run_id=? AND claimed_by=? AND claim_generation=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var taskID, status string
	var revision int64
	var until sql.NullTime
	err := tx.QueryRowContext(ctx, query, fence.RunID, fence.WorkerID, fence.Generation).Scan(&taskID, &status, &revision, &until)
	now := executionNow()
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!until.Valid || !until.Time.After(now) || (status != "claimed" && status != "running" && status != "waiting"))) {
		err = ErrRunClaimConflict
	}
	return taskID, status, revision, now, err
}

func (s *dbStore) RenewRun(ctx context.Context, fence RunFence, lease time.Duration) (time.Time, error) {
	if lease < time.Millisecond {
		return time.Time{}, fmt.Errorf("invalid run lease")
	}
	var renewed time.Time
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		_, _, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return err
		}
		renewed = now.Add(lease).Truncate(time.Millisecond)
		return executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, "UPDATE task_runs SET lease_until=?,updated_at=?,revision=revision+1 WHERE run_id=? AND revision=?", renewed, now, fence.RunID, revision)
	})
	if err != nil {
		return time.Time{}, s.mapRunConflict(err)
	}
	return renewed, nil
}

func (s *dbStore) StartRun(ctx context.Context, fence RunFence) error {
	return s.mapRunConflict(s.withChatTx(ctx, func(tx *sql.Tx) error {
		_, status, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return err
		}
		if status != "claimed" {
			return ErrRunClaimConflict
		}
		return executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, "UPDATE task_runs SET status='running',updated_at=?,revision=revision+1 WHERE run_id=? AND revision=?", now, fence.RunID, revision)
	}))
}

func (s *dbStore) FinishRun(ctx context.Context, fence RunFence, status, summary, statusReason string) error {
	switch status {
	case "succeeded", "failed", "canceled":
	default:
		return fmt.Errorf("invalid terminal run status %q", status)
	}
	return s.mapRunConflict(s.withChatTx(ctx, func(tx *sql.Tx) error {
		taskID, _, revision, now, err := s.lockRun(ctx, tx, fence)
		if err != nil {
			return err
		}
		var goalID string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(goal_id,'') FROM task_runs WHERE run_id=?", fence.RunID).Scan(&goalID); err != nil {
			return err
		}
		if err := executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, "UPDATE task_runs SET status=?,summary=?,status_reason=?,updated_at=?,revision=revision+1 WHERE run_id=? AND revision=?", status, optionalExecutionText(summary), optionalExecutionText(statusReason), now, fence.RunID, revision); err != nil {
			return err
		}
		if err := clearActiveRun(ctx, tx, taskID, fence.RunID, now); err != nil {
			return err
		}
		return clearGoalActiveRun(ctx, tx, goalID, fence.RunID, now)
	}))
}

func (s *dbStore) AppendCheckpoint(ctx context.Context, runID string, cursor int64, checkpoint string) error {
	if !json.Valid([]byte(checkpoint)) {
		return fmt.Errorf("invalid checkpoint JSON")
	}
	return s.mapRunConflict(s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT checkpoint_cursor,revision FROM task_runs WHERE run_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var latest, revision int64
		if err := tx.QueryRowContext(ctx, query, runID).Scan(&latest, &revision); err != nil {
			return mapErr(err, "get checkpoint run")
		}
		now := executionNow()
		if _, err := tx.ExecContext(ctx, "INSERT INTO run_checkpoints (run_id,`cursor`,checkpoint,created_at) VALUES (?,?,?,?)", runID, cursor, checkpoint, now); err != nil {
			return mapErr(err, "append checkpoint")
		}
		// Select the cutoff separately to avoid MySQL's target-table restriction on DELETE subqueries.
		var cutoff int64
		err := tx.QueryRowContext(ctx, "SELECT `cursor` FROM run_checkpoints WHERE run_id=? ORDER BY `cursor` DESC LIMIT 1 OFFSET 4", runID).Scan(&cutoff)
		if err == nil {
			if _, err := tx.ExecContext(ctx, "DELETE FROM run_checkpoints WHERE run_id=? AND `cursor`<?", runID, cutoff); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if cursor <= latest {
			return nil
		}
		return executionAffected(ErrRunClaimConflict, tx.ExecContext, ctx, "UPDATE task_runs SET checkpoint_cursor=?,updated_at=?,revision=revision+1 WHERE run_id=? AND revision=?", cursor, now, runID, revision)
	}))
}
