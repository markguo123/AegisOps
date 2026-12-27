package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrArtifactConflict = errors.New("store: artifact conflict")

type ArtifactSpec struct {
	ArtifactID, ExecutionID, Path, MediaType, SHA256, ObjectRef string
	Size                                                        int64
	RetentionUntil                                              time.Time
}

type Artifact struct {
	ArtifactSpec
	TaskID    sql.NullString
	Status    string
	CreatedAt time.Time
}

type ArtifactStore interface {
	CreateArtifact(context.Context, ArtifactSpec) error
	CompleteArtifact(context.Context, string, string, int64) error
	ExpireArtifact(context.Context, string) error
	GetArtifact(context.Context, string) (*Artifact, error)
	ListArtifactsByExecution(context.Context, string) ([]Artifact, error)
	ListArtifactsByTask(context.Context, string) ([]Artifact, error)
	PurgeExpiredArtifacts(context.Context, time.Time, int) (int64, error)
}

var _ ArtifactStore = (*dbStore)(nil)

const artifactSelect = "SELECT artifact_id,execution_id,task_id,`path`,media_type,size,sha256,status,object_ref,retention_until,created_at FROM artifacts"

func scanArtifact(row scanner) (Artifact, error) {
	var a Artifact
	err := row.Scan(&a.ArtifactID, &a.ExecutionID, &a.TaskID, &a.Path, &a.MediaType,
		&a.Size, &a.SHA256, &a.Status, &a.ObjectRef, &a.RetentionUntil, &a.CreatedAt)
	return a, err
}

func (s *dbStore) assetForUpdate(query string) string {
	if s.dialect.name() == "mysql" {
		return query + " FOR UPDATE"
	}
	return query
}

func (s *dbStore) CreateArtifact(ctx context.Context, spec ArtifactSpec) error {
	if spec.ArtifactID == "" || spec.ExecutionID == "" || spec.Path == "" || spec.MediaType == "" ||
		spec.SHA256 == "" || spec.ObjectRef == "" || spec.Size < 0 || spec.RetentionUntil.IsZero() {
		return fmt.Errorf("invalid artifact")
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		var taskID sql.NullString
		query := s.assetForUpdate("SELECT task_id FROM executions WHERE execution_id=?")
		if err := tx.QueryRowContext(ctx, query, spec.ExecutionID).Scan(&taskID); err != nil {
			return mapErr(err, "get artifact execution")
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO artifacts (artifact_id,execution_id,task_id,`path`,media_type,size,sha256,status,object_ref,retention_until,created_at) VALUES (?,?,?,?,?,?,?,'pending',?,?,?)",
			spec.ArtifactID, spec.ExecutionID, taskID, spec.Path, spec.MediaType, spec.Size, spec.SHA256,
			spec.ObjectRef, spec.RetentionUntil.UTC().Truncate(time.Millisecond), executionNow())
		return mapErr(err, "create artifact")
	})
}

func (s *dbStore) CompleteArtifact(ctx context.Context, artifactID, sha256 string, size int64) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		a, err := s.lockArtifact(ctx, tx, artifactID)
		if err != nil {
			return err
		}
		if a.SHA256 != sha256 || a.Size != size {
			return ErrArtifactConflict
		}
		switch a.Status {
		case "complete":
			return nil
		case "pending":
			return executionAffected(ErrArtifactConflict, tx.ExecContext, ctx,
				"UPDATE artifacts SET status='complete' WHERE artifact_id=? AND status='pending'", artifactID)
		default:
			return ErrArtifactConflict
		}
	})
}

func (s *dbStore) ExpireArtifact(ctx context.Context, artifactID string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		a, err := s.lockArtifact(ctx, tx, artifactID)
		if err != nil {
			return err
		}
		switch a.Status {
		case "expired":
			return nil
		case "pending", "complete":
			if a.Status == "complete" && a.Path == executionOutputPath && strings.HasPrefix(a.ArtifactID, "output-") {
				t := &Tx{tx: tx, dialect: s.dialect}
				if err := t.Release(ctx, a.ObjectRef); err != nil {
					return err
				}
			}
			return executionAffected(ErrArtifactConflict, tx.ExecContext, ctx,
				"UPDATE artifacts SET status='expired' WHERE artifact_id=? AND status IN ('pending','complete')", artifactID)
		default:
			return ErrArtifactConflict
		}
	})
}

func (s *dbStore) lockArtifact(ctx context.Context, tx *sql.Tx, artifactID string) (Artifact, error) {
	a, err := scanArtifact(tx.QueryRowContext(ctx, s.assetForUpdate(artifactSelect+" WHERE artifact_id=?"), artifactID))
	return a, mapErr(err, "lock artifact")
}

func (s *dbStore) GetArtifact(ctx context.Context, artifactID string) (*Artifact, error) {
	a, err := scanArtifact(s.db.QueryRowContext(ctx, artifactSelect+" WHERE artifact_id=?", artifactID))
	if err != nil {
		return nil, mapErr(err, "get artifact")
	}
	return &a, nil
}

func (s *dbStore) ListArtifactsByExecution(ctx context.Context, executionID string) ([]Artifact, error) {
	return listV21(ctx, s.db, scanArtifact, artifactSelect+" WHERE execution_id=? ORDER BY created_at,artifact_id", executionID)
}

func (s *dbStore) ListArtifactsByTask(ctx context.Context, taskID string) ([]Artifact, error) {
	return listV21(ctx, s.db, scanArtifact, artifactSelect+" WHERE task_id=? ORDER BY created_at,artifact_id", taskID)
}

func (s *dbStore) PurgeExpiredArtifacts(ctx context.Context, now time.Time, batch int) (int64, error) {
	return s.purgeV21(ctx, batch, now.UTC().Truncate(time.Millisecond),
		"SELECT artifact_id FROM artifacts WHERE status='expired' AND retention_until<=? ORDER BY retention_until,artifact_id",
		"DELETE FROM artifacts WHERE artifact_id=? AND status='expired' AND retention_until<=?",
		func(row scanner) ([]any, error) {
			id, err := scanV21String(row)
			return []any{id}, err
		}, false)
}
