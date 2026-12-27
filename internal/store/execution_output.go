package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/objectstore"
)

const executionOutputPath = "tool-result.txt"

type ExecutionOutputStore interface {
	ArtifactStore
	PinExecutionOutput(context.Context, ExecutionFence, string, objectstore.Ref, string) error
}

// PinExecutionOutput registers the blob and its execution reference in one
// fenced transaction. Replaying the same upload does not increment references.
func (s *dbStore) PinExecutionOutput(ctx context.Context, fence ExecutionFence, id string, ref objectstore.Ref, driver string) error {
	return s.WithTx(ctx, func(tx *Tx) error {
		status, _, until, err := s.lockCanonicalExecution(ctx, tx.tx, fence)
		if err != nil {
			return err
		}
		now := executionNow()
		if !until.Valid || !until.Time.After(now) || status != "running" {
			return ErrExecutionClaimConflict
		}
		existing, err := s.lockArtifact(ctx, tx.tx, id)
		if err == nil {
			if existing.ExecutionID != fence.ExecutionID || existing.ObjectRef != ref.Key ||
				existing.Status != "complete" || !existing.RetentionUntil.After(now) {
				return ErrArtifactConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var task sql.NullString
		if err := tx.tx.QueryRowContext(ctx, "SELECT task_id FROM executions WHERE execution_id = ?", fence.ExecutionID).Scan(&task); err != nil {
			return err
		}
		if err := tx.Acquire(ctx, ref, driver, fence.WorkerID); err != nil {
			return err
		}
		_, err = tx.tx.ExecContext(ctx, "INSERT INTO artifacts (artifact_id,execution_id,task_id,`path`,media_type,size,sha256,status,object_ref,retention_until,created_at) VALUES (?,?,?,?,?,?,?,'complete',?,?,?)",
			id, fence.ExecutionID, task, executionOutputPath, "text/plain", ref.Size, ref.SHA256, ref.Key, now.Add(7*24*time.Hour), now)
		return err
	})
}

func (s *dbStore) ExpireExecutionOutputs(ctx context.Context, now time.Time) error {
	rows, err := s.db.QueryContext(ctx, "SELECT artifact_id FROM artifacts WHERE status='complete' AND `path`=? AND retention_until<=? ORDER BY retention_until,artifact_id LIMIT 100",
		executionOutputPath, now.UTC())
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if strings.HasPrefix(id, "output-") {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.ExpireArtifact(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}
