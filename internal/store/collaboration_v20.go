package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type CommentSpec struct {
	CommentID, TaskID, AuthorID, Body, ExecutionID, EvidenceRefs string
}

type TaskComment struct {
	CommentID, TaskID, AuthorID, Body string
	ExecutionID                       sql.NullString
	EvidenceRefs                      string
	CreatedAt                         time.Time
}

type ReviewSpec struct {
	ReviewID, TaskID, ReviewerID, Conclusion, Reason, EvidenceRefs string
}

type TaskReview struct {
	ReviewSpec
	CreatedAt time.Time
}

type ShareSpec struct {
	TaskID, UserID, GrantedBy, Rights string
}

type TaskShare struct {
	ShareSpec
	CreatedAt time.Time
}

type TaskCollaborationStore interface {
	CreateComment(context.Context, CommentSpec) error
	GetComment(context.Context, string) (*TaskComment, error)
	ListComments(context.Context, string) ([]TaskComment, error)
	DeleteComment(context.Context, string) error
	CreateReview(context.Context, ReviewSpec) error
	GetReview(context.Context, string) (*TaskReview, error)
	ListReviews(context.Context, string) ([]TaskReview, error)
	UpsertShare(context.Context, ShareSpec) error
	GetShare(context.Context, string, string) (*TaskShare, error)
	ListSharesByTask(context.Context, string) ([]TaskShare, error)
	ListSharesByUser(context.Context, string) ([]TaskShare, error)
	DeleteShare(context.Context, string, string) error
}

var _ TaskCollaborationStore = (*dbStore)(nil)

func collaborationEvidence(value string) (string, error) {
	if value == "" {
		return "[]", nil
	}
	if !strings.HasPrefix(strings.TrimSpace(value), "[") || !json.Valid([]byte(value)) {
		return "", fmt.Errorf("evidence references must be a JSON array")
	}
	return value, nil
}

func (s *dbStore) CreateComment(ctx context.Context, spec CommentSpec) error {
	if spec.CommentID == "" || spec.TaskID == "" || spec.AuthorID == "" || spec.Body == "" {
		return fmt.Errorf("invalid comment spec")
	}
	evidence, err := collaborationEvidence(spec.EvidenceRefs)
	if err != nil {
		return err
	}
	executionID := optionalExecutionText(spec.ExecutionID)
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		revision, err := s.lockEventTask(ctx, tx, spec.TaskID)
		if err != nil {
			return err
		}
		now := executionNow()
		err = executionAffected(ErrNotFound, tx.ExecContext, ctx, "INSERT INTO task_comments (comment_id,task_id,author_id,body,execution_id,evidence_refs,created_at) SELECT ?,task_id,?,?,?,?,? FROM tasks WHERE task_id=? AND (? IS NULL OR EXISTS (SELECT 1 FROM executions WHERE execution_id=?))",
			spec.CommentID, spec.AuthorID, spec.Body, executionID, evidence, now, spec.TaskID, executionID, executionID)
		if err != nil {
			return mapErr(err, "create comment")
		}
		return appendBusinessEvent(ctx, tx, spec.TaskID, "task", spec.TaskID, "comment.created", revision,
			map[string]any{"commentId": spec.CommentID}, now)
	})
}

func (s *dbStore) CreateReview(ctx context.Context, spec ReviewSpec) error {
	if spec.ReviewID == "" || spec.TaskID == "" || spec.ReviewerID == "" {
		return fmt.Errorf("invalid review spec")
	}
	switch spec.Conclusion {
	case "verified", "partial", "failed":
	default:
		return fmt.Errorf("invalid review conclusion %q", spec.Conclusion)
	}
	evidence, err := collaborationEvidence(spec.EvidenceRefs)
	if err != nil {
		return err
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		now := executionNow()
		if err := executionAffected(ErrNotFound, tx.ExecContext, ctx, "UPDATE tasks SET latest_review_id=?,revision=revision+1,updated_at=? WHERE task_id=?", spec.ReviewID, now, spec.TaskID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO task_reviews (review_id,task_id,reviewer_id,conclusion,reason,evidence_refs,created_at) VALUES (?,?,?,?,?,?,?)", spec.ReviewID, spec.TaskID, spec.ReviewerID, spec.Conclusion, spec.Reason, evidence, now)
		if err != nil {
			return mapErr(err, "create review")
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM tasks WHERE task_id=?", spec.TaskID).Scan(&revision); err != nil {
			return err
		}
		return appendBusinessEvent(ctx, tx, spec.TaskID, "task", spec.TaskID, "task.updated", revision,
			map[string]any{"taskId": spec.TaskID, "latestReviewId": spec.ReviewID}, now)
	})
}

func (s *dbStore) UpsertShare(ctx context.Context, spec ShareSpec) error {
	if spec.TaskID == "" || spec.UserID == "" || spec.GrantedBy == "" || (spec.Rights != "read" && spec.Rights != "read+comment") {
		return fmt.Errorf("invalid share spec")
	}
	if _, err := s.Users().Get(ctx, spec.UserID); err != nil {
		return err
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		// Serialize inserts for the same task, including shares whose row does not yet exist.
		shareQuery := "SELECT user_id FROM task_shares WHERE task_id=? AND user_id=?"
		if s.dialect.name() == "mysql" {
			shareQuery += " FOR UPDATE"
		}
		revision, err := s.lockEventTask(ctx, tx, spec.TaskID)
		if err != nil {
			return err
		}
		now := executionNow()
		var userID string
		err = tx.QueryRowContext(ctx, shareQuery, spec.TaskID, spec.UserID).Scan(&userID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, "INSERT INTO task_shares (task_id,user_id,granted_by,"+quoteIdent("rights")+",created_at) VALUES (?,?,?,?,?)", spec.TaskID, spec.UserID, spec.GrantedBy, spec.Rights, now)
		case err == nil:
			_, err = tx.ExecContext(ctx, "UPDATE task_shares SET granted_by=?,"+quoteIdent("rights")+"=? WHERE task_id=? AND user_id=?", spec.GrantedBy, spec.Rights, spec.TaskID, spec.UserID)
		}
		if err != nil {
			return mapErr(err, "upsert share")
		}
		return recordShareChange(ctx, tx, spec.TaskID, revision, now)
	})
}

func (s *dbStore) DeleteComment(ctx context.Context, id string) error {
	return executionAffected(ErrNotFound, s.db.ExecContext, ctx, "DELETE FROM task_comments WHERE comment_id=?", id)
}

func (s *dbStore) DeleteShare(ctx context.Context, taskID, userID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		revision, err := s.lockEventTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := executionAffected(ErrNotFound, tx.ExecContext, ctx, "DELETE FROM task_shares WHERE task_id=? AND user_id=?", taskID, userID); err != nil {
			return err
		}
		return recordShareChange(ctx, tx, taskID, revision, executionNow())
	})
}

func recordShareChange(ctx context.Context, tx *sql.Tx, taskID string, revision int64, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET revision=revision+1,updated_at=? WHERE task_id=?", now, taskID); err != nil {
		return err
	}
	return appendBusinessEvent(ctx, tx, taskID, "task", taskID, "task.updated", revision+1,
		map[string]any{"taskId": taskID}, now)
}

func listCollaboration[T any](ctx context.Context, db *sql.DB, query, id string, scan func(scanner) (T, error)) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, mapErr(err, "list task collaboration records")
	}
	defer rows.Close()
	var items []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, mapErr(err, "scan task collaboration record")
		}
		items = append(items, item)
	}
	return items, mapErr(rows.Err(), "list task collaboration records")
}

var commentSelect = "SELECT comment_id,task_id,author_id,body,execution_id,evidence_refs,created_at FROM task_comments WHERE "

func scanTaskComment(row scanner) (TaskComment, error) {
	var item TaskComment
	err := row.Scan(&item.CommentID, &item.TaskID, &item.AuthorID, &item.Body, &item.ExecutionID, &item.EvidenceRefs, &item.CreatedAt)
	return item, err
}

func (s *dbStore) GetComment(ctx context.Context, id string) (*TaskComment, error) {
	item, err := scanTaskComment(s.db.QueryRowContext(ctx, commentSelect+"comment_id=?", id))
	if err != nil {
		return nil, mapErr(err, "get comment")
	}
	return &item, nil
}

func (s *dbStore) ListComments(ctx context.Context, id string) ([]TaskComment, error) {
	return listCollaboration(ctx, s.db, commentSelect+"task_id=? ORDER BY created_at,comment_id", id, scanTaskComment)
}

var reviewSelect = "SELECT review_id,task_id,reviewer_id,conclusion,reason,evidence_refs,created_at FROM task_reviews WHERE "

func scanTaskReview(row scanner) (TaskReview, error) {
	var item TaskReview
	err := row.Scan(&item.ReviewID, &item.TaskID, &item.ReviewerID, &item.Conclusion, &item.Reason, &item.EvidenceRefs, &item.CreatedAt)
	return item, err
}

func (s *dbStore) GetReview(ctx context.Context, id string) (*TaskReview, error) {
	item, err := scanTaskReview(s.db.QueryRowContext(ctx, reviewSelect+"review_id=?", id))
	if err != nil {
		return nil, mapErr(err, "get review")
	}
	return &item, nil
}

func (s *dbStore) ListReviews(ctx context.Context, id string) ([]TaskReview, error) {
	return listCollaboration(ctx, s.db, reviewSelect+"task_id=? ORDER BY created_at,review_id", id, scanTaskReview)
}

var shareSelect = "SELECT task_id,user_id,granted_by," + quoteIdent("rights") + ",created_at FROM task_shares WHERE "

func scanTaskShare(row scanner) (TaskShare, error) {
	var item TaskShare
	err := row.Scan(&item.TaskID, &item.UserID, &item.GrantedBy, &item.Rights, &item.CreatedAt)
	return item, err
}

func (s *dbStore) GetShare(ctx context.Context, taskID, userID string) (*TaskShare, error) {
	item, err := scanTaskShare(s.db.QueryRowContext(ctx, shareSelect+"task_id=? AND user_id=?", taskID, userID))
	if err != nil {
		return nil, mapErr(err, "get share")
	}
	return &item, nil
}

func (s *dbStore) ListSharesByTask(ctx context.Context, id string) ([]TaskShare, error) {
	return listCollaboration(ctx, s.db, shareSelect+"task_id=? ORDER BY user_id", id, scanTaskShare)
}

func (s *dbStore) ListSharesByUser(ctx context.Context, id string) ([]TaskShare, error) {
	return listCollaboration(ctx, s.db, shareSelect+"user_id=? ORDER BY task_id", id, scanTaskShare)
}
