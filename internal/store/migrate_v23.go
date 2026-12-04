package store

import (
	"context"
	"database/sql"
	"fmt"
)

func migrateV23(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, col := range []column{
		{name: "target_type", kind: colText, def: "'" + GrantTargetCluster + "'"},
		{name: "host_id", kind: colText, def: "''"},
	} {
		if _, err := tx.ExecContext(ctx, d.addColumn("authz_grants", col)); err != nil && !d.isDuplicateColumnErr(err) {
			return fmt.Errorf("add authz_grants.%s: %w", col.name, err)
		}
	}
	return nil
}
