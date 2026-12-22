package store

import (
	"context"
	"database/sql"
)

func migrateBuiltinAdministrator(ctx context.Context, tx *sql.Tx, d dialect) error {
	if _, err := tx.ExecContext(ctx, "ALTER TABLE users ADD COLUMN builtin_slot INTEGER NULL"); err != nil && !d.isDuplicateColumnErr(err) {
		return err
	}
	// NULL permits ordinary users. The single reserved slot identifies the bootstrap account.
	_, err := tx.ExecContext(ctx, "CREATE UNIQUE INDEX uk_users_builtin_slot ON users(builtin_slot)")
	if d.isDuplicateIndexErr(err) {
		return nil
	}
	return err
}
