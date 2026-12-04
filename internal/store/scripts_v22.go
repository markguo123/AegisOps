package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrScriptConflict = errors.New("store: script conflict")

type Script struct {
	ScriptID, Name, Description string
	Enabled                     bool
	LatestVersion, Revision     int64
	CreatedAt, UpdatedAt        time.Time
}

type ScriptVersionSpec struct {
	ScriptID, ContentRef, ContentSHA256, CreatedBy           string
	Version                                                  int64
	Runtime, DependencySpec, ParameterSchema, ArtifactPolicy string
}

type ScriptVersion struct {
	ScriptVersionSpec
	CreatedAt time.Time
}

type ScriptStore interface {
	CreateScript(context.Context, string, string, string) error
	SetScriptEnabled(context.Context, string, int64, bool) error
	AddScriptVersion(context.Context, ScriptVersionSpec) error
	GetScript(context.Context, string) (*Script, error)
	ListScripts(context.Context) ([]Script, error)
	GetScriptVersion(context.Context, string, int64) (*ScriptVersion, error)
	ListScriptVersions(context.Context, string) ([]ScriptVersion, error)
}

var _ ScriptStore = (*dbStore)(nil)

const scriptSelect = "SELECT script_id,name,description,enabled,latest_version,revision,created_at,updated_at FROM scripts"
const scriptVersionSelect = "SELECT script_id,version,content_ref,content_sha256,runtime,dependency_spec,parameter_schema,artifact_policy,created_by,created_at FROM script_versions"

func scanScript(row scanner) (Script, error) {
	var script Script
	err := row.Scan(&script.ScriptID, &script.Name, &script.Description, &script.Enabled, &script.LatestVersion,
		&script.Revision, &script.CreatedAt, &script.UpdatedAt)
	return script, err
}

func scanScriptVersion(row scanner) (ScriptVersion, error) {
	var v ScriptVersion
	err := row.Scan(&v.ScriptID, &v.Version, &v.ContentRef, &v.ContentSHA256, &v.Runtime, &v.DependencySpec,
		&v.ParameterSchema, &v.ArtifactPolicy, &v.CreatedBy, &v.CreatedAt)
	return v, err
}

func (s *dbStore) CreateScript(ctx context.Context, scriptID, name, description string) error {
	if scriptID == "" || name == "" {
		return fmt.Errorf("invalid script")
	}
	now := executionNow()
	_, err := s.db.ExecContext(ctx, "INSERT INTO scripts (script_id,name,description,revision,created_at,updated_at) VALUES (?,?,?,1,?,?)",
		scriptID, name, description, now, now)
	return mapErr(err, "create script")
}

func (s *dbStore) SetScriptEnabled(ctx context.Context, scriptID string, expectedRevision int64, enabled bool) error {
	return executionAffected(ErrScriptConflict, s.db.ExecContext, ctx,
		"UPDATE scripts SET enabled=?,revision=revision+1,updated_at=? WHERE script_id=? AND revision=?",
		enabled, executionNow(), scriptID, expectedRevision)
}

func (s *dbStore) AddScriptVersion(ctx context.Context, spec ScriptVersionSpec) error {
	if spec.ScriptID == "" || spec.Version <= 0 || spec.ContentRef == "" || spec.ContentSHA256 == "" || spec.CreatedBy == "" {
		return fmt.Errorf("invalid script version")
	}
	for _, field := range []*string{&spec.Runtime, &spec.DependencySpec, &spec.ParameterSchema, &spec.ArtifactPolicy} {
		if *field == "" {
			*field = "{}"
		}
		if !json.Valid([]byte(*field)) {
			return fmt.Errorf("invalid script version JSON")
		}
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		var latest int64
		query := s.assetForUpdate("SELECT latest_version FROM scripts WHERE script_id=?")
		if err := tx.QueryRowContext(ctx, query, spec.ScriptID).Scan(&latest); err != nil {
			return mapErr(err, "lock script")
		}
		if spec.Version <= latest {
			// An existing version is a duplicate. An unused version below the head is stale.
			var found int64
			query := s.assetForUpdate("SELECT version FROM script_versions WHERE script_id=? AND version=?")
			err := tx.QueryRowContext(ctx, query, spec.ScriptID, spec.Version).Scan(&found)
			switch err {
			case nil:
				return ErrExists
			case sql.ErrNoRows:
				return ErrScriptConflict
			default:
				return mapErr(err, "check script version")
			}
		}
		now := executionNow()
		_, err := tx.ExecContext(ctx, "INSERT INTO script_versions (script_id,version,content_ref,content_sha256,runtime,dependency_spec,parameter_schema,artifact_policy,created_by,created_at) VALUES (?,?,?,?,?,?,?,?,?,?)",
			spec.ScriptID, spec.Version, spec.ContentRef, spec.ContentSHA256, spec.Runtime, spec.DependencySpec, spec.ParameterSchema, spec.ArtifactPolicy, spec.CreatedBy, now)
		if err != nil {
			return mapErr(err, "add script version")
		}
		return executionAffected(ErrScriptConflict, tx.ExecContext, ctx,
			"UPDATE scripts SET latest_version=?,revision=revision+1,updated_at=? WHERE script_id=? AND latest_version=?",
			spec.Version, now, spec.ScriptID, latest)
	})
}

func (s *dbStore) GetScript(ctx context.Context, scriptID string) (*Script, error) {
	script, err := scanScript(s.db.QueryRowContext(ctx, scriptSelect+" WHERE script_id=?", scriptID))
	if err != nil {
		return nil, mapErr(err, "get script")
	}
	return &script, nil
}

func (s *dbStore) ListScripts(ctx context.Context) ([]Script, error) {
	return listV21(ctx, s.db, scanScript, scriptSelect+" ORDER BY script_id")
}

func (s *dbStore) GetScriptVersion(ctx context.Context, scriptID string, version int64) (*ScriptVersion, error) {
	v, err := scanScriptVersion(s.db.QueryRowContext(ctx, scriptVersionSelect+" WHERE script_id=? AND version=?", scriptID, version))
	if err != nil {
		return nil, mapErr(err, "get script version")
	}
	return &v, nil
}

func (s *dbStore) ListScriptVersions(ctx context.Context, scriptID string) ([]ScriptVersion, error) {
	return listV21(ctx, s.db, scanScriptVersion, scriptVersionSelect+" WHERE script_id=? ORDER BY version", scriptID)
}
