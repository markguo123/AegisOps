package store

import (
	"context"
	"fmt"
)

// checkChatColumnCapacity detects schema drift that can break chat delivery
// even when the recorded migration version is current.
func (s *dbStore) checkChatColumnCapacity(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT TABLE_NAME, COLUMN_NAME, COALESCE(CHARACTER_OCTET_LENGTH, 0)
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE()
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns := make(map[string]int64)
	for rows.Next() {
		var table, column string
		var capacity int64
		if err := rows.Scan(&table, &column, &capacity); err != nil {
			return err
		}
		columns[table+"."+column] = capacity
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return validateChatColumnCapacity(columns)
}

func validateChatColumnCapacity(columns map[string]int64) error {
	check := func(table, name string, long bool) error {
		key := table + "." + name
		capacity, ok := columns[key]
		if !ok {
			return fmt.Errorf("missing column %s", key)
		}
		if long && capacity < (1<<24)-1 {
			return fmt.Errorf("%s capacity is %d bytes, expected at least MEDIUMTEXT capacity", key, capacity)
		}
		return nil
	}
	for _, schema := range [][]tableSpec{schemaV1, schemaV2, schemaV4, schemaV6, schemaV13, schemaV19, schemaV20, schemaV21, schemaV22} {
		for _, table := range schema {
			for _, c := range table.cols {
				if err := check(table.name, c.name, c.kind == colLong || c.kind == colBytes); err != nil {
					return err
				}
			}
		}
	}
	// These tables are declared inside individual migrations instead of
	// the shared schema slices above.
	for _, key := range []string{
		"schema_migrations.version", "session_idempotency_keys.session_id", "session_idempotency_secret.id",
		"tool_executions.execution_id", "tool_execution_outbox.execution_id",
		"report_retention_policies.cluster_id", "report_retention_previews.token_hash", "report_retention_runs.id",
		"goal_heads.goal_id", "auto_read_decisions.decision_id", "web_sessions.token_hash",
	} {
		if _, ok := columns[key]; !ok {
			return fmt.Errorf("missing column %s", key)
		}
	}
	for _, name := range turnUpsertColumns {
		if err := check("turns", name, name == "failure_counts" || name == "config_snapshot"); err != nil {
			return err
		}
	}
	return check("sessions", "data", true)
}
