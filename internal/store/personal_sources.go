package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

func migratePersonalSources(ctx context.Context, tx *sql.Tx, d dialect) error {
	extras := []column{{name: "session_id", kind: colText, nullable: true}, {name: "origin_type", kind: colText, def: "'task'"}, {name: "goal_id", kind: colText, nullable: true}, {name: "goal_version", kind: colInt, def: "0"}}
	for _, name := range []string{"task_runs", "task_approvals"} {
		if d.name() == "mysql" {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+name+" MODIFY COLUMN task_id VARCHAR(191) NULL"); err != nil {
				return err
			}
			if name == "task_approvals" {
				for _, c := range extras {
					if _, err := tx.ExecContext(ctx, d.addColumn(name, c)); err != nil && !d.isDuplicateColumnErr(err) {
						return err
					}
				}
			}
			continue
		}
		var target tableSpec
		for _, t := range schemaV20 {
			if t.name == name {
				target = t
				target.cols = append([]column{}, t.cols...)
				break
			}
		}
		for i := range target.cols {
			if target.cols[i].name == "task_id" {
				target.cols[i].nullable = true
			}
		}
		if name == "task_runs" {
			target.cols = append(target.cols, column{name: "evidence_refs", kind: colLong, nullable: true})
		}
		original := append([]column{}, target.cols...)
		if name == "task_approvals" {
			target.cols = append(target.cols, extras...)
		}
		target.name = name + "_source_upgrade"
		if _, err := tx.ExecContext(ctx, d.createTable(target)); err != nil {
			return err
		}
		var names []string
		for _, c := range original {
			names = append(names, "`"+c.name+"`")
		}
		cols := strings.Join(names, ",")
		for _, statement := range []string{"INSERT INTO " + target.name + " (" + cols + ") SELECT " + cols + " FROM " + name, "DROP TABLE " + name, "ALTER TABLE " + target.name + " RENAME TO " + name} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("personal source migration: %w", err)
			}
		}
		for _, idx := range schemaV20Indexes {
			if idx.table == name {
				if _, err := tx.ExecContext(ctx, d.createIndex(idx.name, idx.table, idx.cols)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (s *dbStore) lockPersonalSource(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	query := "SELECT user_id FROM sessions WHERE id=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var actor string
	if err := tx.QueryRowContext(ctx, query, sessionID).Scan(&actor); err != nil {
		return "", mapErr(err, "lock personal source")
	}
	if actor == "" {
		return "", ErrRunClaimConflict
	}
	return actor, nil
}
