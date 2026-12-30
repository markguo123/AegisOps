package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

func (s *dbStore) bindOperationSourceTx(ctx context.Context, tx *sql.Tx, spec ExecutionSpec) error {
	var target struct {
		Source string `json:"source"`
	}
	if json.Unmarshal([]byte(spec.Target), &target) != nil || target.Source == "" {
		return ErrExecutionResultConflict
	}
	var actor, run, session, version, status string
	query := "SELECT actor_id,COALESCE(run_id,''),COALESCE(session_id,''),credential_version,status FROM executions WHERE execution_id=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	if err := tx.QueryRowContext(ctx, query, target.Source).Scan(&actor, &run, &session, &version, &status); err != nil {
		return err
	}
	if actor != spec.ActorID || run != spec.RunID && spec.ToolName != "create_resource" || session != spec.SessionID || version != spec.CredentialVersion || status != "succeeded" {
		return ErrExecutionResultConflict
	}
	id := ExecutionFieldDigest("operation-source\x00" + target.Source)
	raw, _ := json.Marshal(map[string]string{"kind": "operation_source_binding", "source": target.Source})
	_, err := tx.ExecContext(ctx, "INSERT INTO gateway_requests(observation_id,execution_id,gateway_id,data,used_by,created_at) VALUES(?,?,?,?,?,?)", id, target.Source, "controlapi", string(raw), spec.ExecutionID, executionNow())
	if err != nil {
		return ErrExecutionResultConflict
	}
	return nil
}
